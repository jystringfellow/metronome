package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/supervise"
)

func TestNotifyRulesHelperProcess(t *testing.T) {
	dir := os.Getenv("EXAMPLE_NOTIFY_TEST")
	if dir == "" {
		return
	}
	phase := os.Getenv("METRONOME_NOTIFY_PHASE")
	label := "wait"
	if phase == "rules" {
		label = "rule"
	}
	for _, key := range notifyCredentialKeys {
		if _, ok := os.LookupEnv(key); ok {
			os.Exit(2)
		}
	}
	data, err := os.ReadFile(os.Getenv("METRONOME_WAITS"))
	if err != nil {
		os.Exit(2)
	}
	var input struct {
		Workstream string `json:"workstream"`
		Waits      []struct {
			ID   string `json:"id"`
			Kind string `json:"kind"`
		} `json:"waits"`
	}
	if json.Unmarshal(data, &input) != nil || input.Workstream != "default" || len(input.Waits) == 0 {
		os.Exit(2)
	}
	delivered := make([]string, 0, len(input.Waits))
	for _, pair := range input.Waits {
		if (pair.Kind == "rule") != (phase == "rules") {
			os.Exit(2)
		}
		delivered = append(delivered, pair.ID)
	}
	if os.WriteFile(filepath.Join(dir, label+"-attempt"), data, 0600) != nil {
		os.Exit(2)
	}
	mode, _ := os.ReadFile(filepath.Join(dir, "mode"))
	waitForFile := func(name string) {
		for {
			if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	switch label + ":" + string(mode) {
	case "rule:fail":
		waitForFile("release-rule")
		fmt.Fprintln(os.Stderr, strings.Join(notifySentinels, " "))
		os.Exit(3)
	case "rule:hang":
		time.Sleep(time.Minute)
	case "wait:gate":
		waitForFile("release-wait")
	}
	if json.NewEncoder(os.Stdout).Encode(map[string][]string{"delivered": delivered}) != nil {
		os.Exit(2)
	}
	os.Exit(0)
}

type ruleNotifyTransport func(*http.Request) (*http.Response, error)

func (transport ruleNotifyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return transport(req)
}

func startRuleNotify(t *testing.T, h *notifyHarness, every string, timeout time.Duration, mode string, transport func(http.RoundTripper) http.RoundTripper, scheduling ...supervise.Options) (context.Context, func()) {
	t.Helper()
	t.Setenv("METRONOME_NOTIFY_PHASE", "")
	h.mode(mode)
	if transport != nil {
		h.client.HTTP.Transport = transport(h.client.HTTP.Transport)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	local := app{client: h.client, out: &h.out, errOut: &h.errOut, notifyRulesTimeout: timeout}
	config := instance.Config{Workstreams: []instance.Workstream{{Name: "default", Notify: &instance.Notify{
		Schedule: instance.Schedule{Every: every, Actor: "instance"}, Command: []string{os.Args[0], "-test.run=^TestNotifyRulesHelperProcess$"}, Rules: true,
	}}}}
	done := make(chan struct{})
	options := supervise.Options{Health: h.health, Out: &h.out, Err: &h.errOut}
	if len(scheduling) != 0 {
		options.Wait, options.Now = scheduling[0].Wait, scheduling[0].Now
	}
	go func() {
		defer close(done)
		supervise.Run(ctx, local.instanceLoops(config), options)
	}()
	stop := func() { cancel(); <-done }
	t.Cleanup(stop)
	return ctx, stop
}

func addFlagRule(h *notifyHarness) {
	h.t.Helper()
	auth := flow.WithAuth(h.t.Context(), "https://example.com", "pat-id")
	h.must(h.engine.AddRule(auth, "pat", "", "default", flow.RuleSpec{Trigger: flow.EvFlagRaised}))
}

func waitForRuleNotify(t *testing.T, ctx context.Context, description string, ready func() bool) {
	t.Helper()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for !ready() {
		select {
		case <-ctx.Done():
			t.Fatalf("waiting for %s: %v", description, ctx.Err())
		case <-ticker.C:
		}
	}
}

func ruleHealth(h *notifyHarness) supervise.LoopStatus {
	for _, loop := range h.health.Snapshot().Loops {
		if loop.Kind == "notify_rules" {
			return loop
		}
	}
	return supervise.LoopStatus{}
}

func waitsRecorded(h *notifyHarness, flag string, after int64) bool {
	return slices.ContainsFunc(h.engine.EventsAfter(after, 0), func(event flow.Event) bool {
		return event.Type == flow.EvWaitsNotified && bytes.Contains(event.Data, []byte(`"ask:`+flag+`"`))
	})
}

func TestNotifyRulesFailuresDoNotDelayWaits(t *testing.T) {
	for _, test := range []struct {
		name, mode, slowPath string
		want                 error
	}{
		{"slow batch", "ok", "/notify/rules/batch", errRuleMatches},
		{"slow record", "ok", "/notify/rules/record", errRuleRecord},
		{"hanging child", "hang", "", nil},
		{"failed child", "fail", "", errRuleCommand},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newNotifyHarness(t)
			h.seedItems("pat", "pat")
			addFlagRule(h)
			h.ask("I1", "pat")
			var clockMu sync.Mutex
			now := time.Now()
			clock := func() time.Time {
				clockMu.Lock()
				defer clockMu.Unlock()
				return now
			}
			var advance sync.Once
			started := make(chan struct{}, 16)
			scheduled := make(chan time.Duration, 1)
			nextRound := make(chan struct{})
			var firstWait sync.Once
			wait := func(ctx context.Context, delay time.Duration) error {
				first := false
				firstWait.Do(func() { first = true })
				if first {
					scheduled <- delay
					select {
					case <-nextRound:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				<-ctx.Done()
				return ctx.Err()
			}
			slowStarted := make(chan struct{})
			unblock := make(chan struct{})
			var signal sync.Once
			ctx, stop := startRuleNotify(t, h, "1s", time.Minute, test.mode, func(base http.RoundTripper) http.RoundTripper {
				return ruleNotifyTransport(func(req *http.Request) (*http.Response, error) {
					if strings.HasSuffix(req.URL.Path, "/notify/batch") {
						select {
						case started <- struct{}{}:
						default:
						}
					}
					if test.slowPath != "" && strings.HasSuffix(req.URL.Path, test.slowPath) {
						signal.Do(func() { close(slowStarted) })
						// Only the test releases this request; even commitCtx's
						// deadline cannot end the rule before both wait records.
						<-unblock
						return nil, errors.New("example transport failure")
					}
					response, err := base.RoundTrip(req)
					if strings.HasSuffix(req.URL.Path, "/notify/record") {
						advance.Do(func() {
							clockMu.Lock()
							now = now.Add(250 * time.Millisecond)
							clockMu.Unlock()
						})
					}
					return response, err
				})
			}, supervise.Options{Wait: wait, Now: clock})
			t.Cleanup(func() {
				if test.mode == "fail" {
					_ = os.WriteFile(filepath.Join(h.dir, "release-rule"), nil, 0600)
				}
				select {
				case <-unblock:
				default:
					close(unblock)
				}
			})
			nextStart := func() {
				t.Helper()
				select {
				case <-started:
				case <-ctx.Done():
					t.Fatal("missing wait round")
				}
			}
			nextStart()
			waitForRuleNotify(t, ctx, "first wait record", func() bool { return waitsRecorded(h, "F1", 0) })
			if test.slowPath != "" {
				waitForRuleNotify(t, ctx, "slow rule request", func() bool {
					select {
					case <-slowStarted:
						return true
					default:
						return false
					}
				})
			} else {
				waitForRuleNotify(t, ctx, "rule child start", func() bool {
					_, err := os.Stat(filepath.Join(h.dir, "rule-attempt"))
					return err == nil
				})
			}
			seq := h.engine.LastSeq()
			h.ask("I2", "pat")
			select {
			case delay := <-scheduled:
				if delay != 750*time.Millisecond {
					t.Fatalf("wait schedule = %s, want 750ms after 250ms of work", delay)
				}
			case <-ctx.Done():
				t.Fatal("wait round did not schedule")
			}
			if !ruleHealth(h).Running {
				t.Fatal("rule round returned while its gate was held")
			}
			close(nextRound)
			nextStart()
			waitForRuleNotify(t, ctx, "new wait record", func() bool { return waitsRecorded(h, "F2", seq) })
			// Both wait records precede releasing the rule's request/child gate.
			if !ruleHealth(h).Running {
				t.Fatal("rule round returned before the second wait record")
			}
			close(unblock)
			if test.mode == "fail" {
				if err := os.WriteFile(filepath.Join(h.dir, "release-rule"), nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if test.want != nil {
				waitForRuleNotify(t, ctx, "rule-specific failure", func() bool { return ruleHealth(h).LastError == test.want.Error() })
			}
			// The hanging child is cancelled after isolation is established. Its
			// deadline outcome is exercised separately below with a real timeout.
			stop()
			for _, sentinel := range notifySentinels {
				if strings.Contains(h.out.String()+h.errOut.String()+ruleHealth(h).LastError, sentinel) {
					t.Fatal("child details leaked")
				}
			}
		})
	}
}

// The real deadline is checked independently of wait ordering: a busy runner
// cannot make the isolation assertions race against this deliberately short budget.
func TestNotifyRulesHangingChildDeadline(t *testing.T) {
	h := newNotifyHarness(t)
	h.seedItems("pat")
	addFlagRule(h)
	h.ask("I1", "pat")
	started := time.Now()
	ctx, stop := startRuleNotify(t, h, "1s", 1500*time.Millisecond, "hang", nil)
	waitForRuleNotify(t, ctx, "rule deadline", func() bool { return ruleHealth(h).LastError == errRuleDeadline.Error() })
	if time.Since(started) < 1500*time.Millisecond {
		t.Fatal("rule deadline fired early")
	}
	if _, err := os.Stat(filepath.Join(h.dir, "rule-attempt")); err != nil {
		t.Fatalf("hanging child never started: %v", err)
	}
	stop()
}

func TestNotifyRulesWithoutWaitsAndEmptyBatch(t *testing.T) {
	for _, hasMatch := range []bool{false, true} {
		t.Run(fmt.Sprint(hasMatch), func(t *testing.T) {
			h := newNotifyHarness(t)
			h.seedItems("pat")
			if hasMatch {
				addFlagRule(h)
				h.ask("I1", "pat")
				h.must(h.engine.ResolveFlagAsOwner(t.Context(), "pat", "", "F1", "Example answer", "pat"))
			}
			ctx, stop := startRuleNotify(t, h, "5s", 0, "ok", nil)
			waitForRuleNotify(t, ctx, "rule summary", func() bool { return ruleHealth(h).State == "healthy" })
			stop()
			_, attempted := os.Stat(filepath.Join(h.dir, "rule-attempt"))
			_, waited := os.Stat(filepath.Join(h.dir, "wait-attempt"))
			if (attempted == nil) != hasMatch || !os.IsNotExist(waited) {
				t.Fatal(attempted, waited)
			}
			want := "no rule matches to notify"
			if hasMatch {
				want = "notified 1 rule match(es), 0 skipped"
			}
			if health := ruleHealth(h); health.Summary != want || health.EverySeconds != 5 {
				t.Fatal(health)
			}
		})
	}
}

func TestNotifyRulesStartAfterActiveWaitChild(t *testing.T) {
	h := newNotifyHarness(t)
	h.seedItems("pat")
	addFlagRule(h)
	h.ask("I1", "pat")
	fileExists := func(name string) bool {
		_, err := os.Stat(filepath.Join(h.dir, name))
		return err == nil
	}
	batches := make(chan struct{}, 1)
	ctx, _ := startRuleNotify(t, h, "1s", 4*time.Second, "gate", func(base http.RoundTripper) http.RoundTripper {
		return ruleNotifyTransport(func(req *http.Request) (*http.Response, error) {
			if strings.HasSuffix(req.URL.Path, "/notify/rules/batch") {
				ticker := time.NewTicker(5 * time.Millisecond)
				defer ticker.Stop()
				for !fileExists("wait-attempt") {
					select {
					case <-req.Context().Done():
						return nil, req.Context().Err()
					case <-ticker.C:
					}
				}
				select {
				case batches <- struct{}{}:
				default:
				}
			}
			return base.RoundTrip(req)
		})
	})
	select {
	case <-batches:
	case <-ctx.Done():
		t.Fatal("rule batch did not reach the server while waits were active")
	}
	time.Sleep(80 * time.Millisecond)
	if fileExists("rule-attempt") {
		t.Fatal("rule child spawned during active wait child")
	}
	if err := os.WriteFile(filepath.Join(h.dir, "release-wait"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	waitForRuleNotify(t, ctx, "rule delivery after wait completion", func() bool { return ruleHealth(h).State == "healthy" })
	if !fileExists("rule-attempt") || !waitsRecorded(h, "F1", 0) {
		t.Fatal("both notifications should have been recorded")
	}
}
