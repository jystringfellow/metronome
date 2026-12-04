package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/store"
	"github.com/jystringfellow/metronome/internal/supervise"
)

var notifySentinels = []string{"private-body-sentinel", "private-target-sentinel", "private-credential-sentinel"}
var notifyCredentialKeys = []string{"METRONOME_TOKEN", "METRONOME_CREDENTIALS", "METRONOME_RUN_TOKEN", "METRONOME_SLACK_BOT_TOKEN", "METRONOME_SLACK_APP_TOKEN", "GH_TOKEN", "GITHUB_TOKEN"}

func TestNotifyReportWithSecretFileEnv(t *testing.T) {
	writeSecretTestFile(t, "EXAMPLE_NOTIFY_PRIVATE", "example-notify-value")
	writeSecretTestFile(t, "GH_TOKEN", "example-github-token")
	files, err := resolveSecretFiles([]string{"EXAMPLE_NOTIFY_PRIVATE", "GH_TOKEN"})
	if err != nil {
		t.Fatal(err)
	}
	local := &app{fileSecrets: files}
	base := local.secretFileEnv(os.Environ())
	args := []string{"sh", "-ec", `
		test "$EXAMPLE_NOTIFY_PRIVATE" = example-notify-value
		test -z "${EXAMPLE_NOTIFY_PRIVATE_FILE+x}${GH_TOKEN+x}${GH_TOKEN_FILE+x}"
		printf 'ready'
	`}
	if err := runReportCommand(t.Context(), base, args, "METRONOME_WAITS", "waits.json", nil, nil,
		deliveryErrors{errNotifyInput, errNotifyCommand, errNotifyReport},
		func(body []byte) bool { return string(body) == "ready" }); err != nil {
		t.Fatal(err)
	}
}

type notifyAttempt struct {
	Waits     []flow.WaitPair
	Env       []string
	InputFile string
	Mode      os.FileMode
}

func TestNotifyHelperProcess(t *testing.T) {
	dir := os.Getenv("EXAMPLE_NOTIFY_TEST")
	if dir == "" {
		return
	}
	check := func(err error) {
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
	}
	read := func(path string) []byte {
		data, err := os.ReadFile(path)
		check(err)
		return data
	}
	file := os.Getenv("METRONOME_WAITS")
	var batch api.NotifyBatchResponse
	check(json.Unmarshal(read(file), &batch))
	info, err := os.Stat(file)
	check(err)
	var env []string
	keys := append(slices.Clone(notifyCredentialKeys), "METRONOME_WORKSTREAM", "METRONOME_WAITS")
	for _, key := range keys {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	attempt, err := json.Marshal(notifyAttempt{Waits: batch.Waits, Env: env, InputFile: file, Mode: info.Mode().Perm()})
	check(err)
	check(os.WriteFile(filepath.Join(dir, "attempt"), attempt, 0600))
	var ids []string
	for _, pair := range batch.Waits {
		ids = append(ids, pair.ID)
	}
	mode := string(read(filepath.Join(dir, "mode")))
	if mode == "hook" {
		response, err := http.Post(os.Getenv("EXAMPLE_NOTIFY_HOOK"), "application/json", nil)
		check(err)
		check(response.Body.Close())
		if response.StatusCode != 204 {
			os.Exit(2)
		}
		mode = "ok"
	}
	secret := strings.Join(append(slices.Clone(os.Args[3:]), os.Getenv("EXAMPLE_NOTIFY_PRIVATE")), " ")
	fmt.Fprintln(os.Stderr, secret)
	report := func(ids []string) string {
		data, err := json.Marshal(struct {
			Delivered []string `json:"delivered"`
		}{Delivered: ids})
		check(err)
		return string(data)
	}
	switch mode {
	case "ok":
		path := filepath.Join(dir, "delivered")
		previous, err := os.ReadFile(path)
		if !os.IsNotExist(err) {
			check(err)
		}
		seen := strings.Fields(string(previous))
		for _, id := range ids {
			if !slices.Contains(seen, id) {
				seen = append(seen, id)
			}
		}
		check(os.WriteFile(path, []byte(strings.Join(seen, "\n")), 0600))
		slices.Reverse(ids)
		fmt.Println(report(ids))
	case "exit":
		fmt.Println(report(ids))
		os.Exit(3)
	case "malformed":
		fmt.Println(secret)
	case "extra":
		fmt.Printf(`{"extra":%q,%s`, secret, strings.TrimPrefix(report(ids), "{"))
	case "repeated":
		fmt.Print(strings.TrimSuffix(report(ids), "}") + `,"delivered":[]}`)
	case "trailing":
		fmt.Print(report(ids) + ` {}`)
	case "oversized":
		signal.Ignore(syscall.SIGPIPE)
		chunk := strings.Repeat(secret, 1024)
		for {
			_, _ = io.WriteString(os.Stdout, chunk)
		}
	case "duplicate":
		fmt.Println(report(append(ids, ids[0])))
	case "unknown":
		fmt.Println(report(append(ids, "n-unknown")))
	case "missing":
		fmt.Println(report(ids[:len(ids)-1]))
	default:
		os.Exit(2)
	}
	os.Exit(0)
}

type notifyFailStore struct {
	*store.SQLite
	fail atomic.Bool
}

func (storage *notifyFailStore) Append(ctx context.Context, events []flow.Event) ([]flow.Event, error) {
	for _, event := range events {
		if event.Type == flow.EvWaitsNotified && storage.fail.Swap(false) {
			return nil, errors.New("injected append error")
		}
	}
	return storage.SQLite.Append(ctx, events)
}

type notifyHarness struct {
	t             *testing.T
	engine        *flow.Engine
	storage       *notifyFailStore
	client        *api.Client
	health        *supervise.Health
	dir           string
	out, errOut   bytes.Buffer
	finishedRound chan struct{}
	advance       chan struct{}
	loopCtx       context.Context
	clock         time.Time
	recordedAfter int64
}

func newNotifyHarness(t *testing.T) *notifyHarness {
	t.Helper()
	dir := t.TempDir()
	sqlite, err := store.OpenSQLite(t.Context(), filepath.Join(dir, "notify.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlite.Close() })
	h := &notifyHarness{t: t, dir: dir, storage: &notifyFailStore{SQLite: sqlite}, clock: time.Now()}
	h.engine, err = flow.NewEngine(t.Context(), flow.DefaultConfig(), h.storage, func() time.Time { return h.clock })
	if err != nil {
		t.Fatal(err)
	}
	service := api.NewService()
	service.Ready(h.engine, h.storage)
	h.client = &api.Client{BaseURL: "http://127.0.0.1", HTTP: api.LocalHTTP(service), Actor: "instance"}
	h.health = supervise.NewHealth(time.Now, nil)
	t.Setenv("EXAMPLE_NOTIFY_TEST", dir)
	t.Setenv("EXAMPLE_NOTIFY_PRIVATE", strings.Join(notifySentinels, " "))
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	for _, key := range notifyCredentialKeys {
		t.Setenv(key, notifySentinels[2]+"-"+key)
	}
	return h
}

func (h *notifyHarness) must(result flow.Result, err error) flow.Result {
	h.t.Helper()
	if err != nil {
		h.t.Fatal(err)
	}
	return result
}

func (h *notifyHarness) ask(item, owner string) {
	h.t.Helper()
	ctx := h.t.Context()
	h.must(h.engine.RaiseFlag(ctx, "pat", "", flow.Subject{Kind: flow.SubjectItem, ID: item}, flow.AskAnswer, "Example question", owner))
}

func (h *notifyHarness) seedItems(owners ...string) {
	h.t.Helper()
	var backlog []flow.BacklogItem
	for index, owner := range owners {
		backlog = append(backlog, flow.BacklogItem{Ref: fmt.Sprintf("ACME-%d", index+1), Title: "Example", Owner: owner})
	}
	h.must(h.engine.SyncBacklog(h.t.Context(), "pat", "", "default", backlog))
}

func (h *notifyHarness) review() string {
	h.t.Helper()
	ctx := h.t.Context()
	h.must(h.engine.StartPlan(ctx, "pat", "", "", "I2"))
	h.must(h.engine.ProposePlan(ctx, "planner", "", "I2", []flow.SliceSpec{{Title: "Example", Repo: "acme/app", Approvers: []string{"sam", "rev"}}}, ""))
	h.must(h.engine.ApprovePlan(ctx, "pat", "", "I2", nil))
	h.must(h.engine.Claim(ctx, "pat", "", "example", "", ""))
	var id string
	h.engine.View(func(state *flow.State) { id = state.Items["I2"].Slices[0] })
	h.must(h.engine.Submit(ctx, "pat", "", "R1", "example"))
	h.must(h.engine.PROpened(ctx, "github", "", id, "acme/app", 1, "old"))
	h.must(h.engine.ChecksCompleted(ctx, "github", "", id, "old", true))
	h.must(h.engine.ReadyForReview(ctx, "github", "", id))
	return id
}

func (h *notifyHarness) mode(mode string) {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(h.dir, "mode"), []byte(mode), 0600); err != nil {
		h.t.Fatal(err)
	}
}

func (h *notifyHarness) start(mode string, limit int) {
	h.t.Helper()
	h.mode(mode)
	ctx, cancel := context.WithTimeout(h.t.Context(), 20*time.Second)
	h.loopCtx = ctx
	h.finishedRound, h.advance = make(chan struct{}), make(chan struct{})
	local := app{client: h.client, out: &h.out, errOut: &h.errOut}
	cmd := append([]string{os.Args[0], "-test.run=^TestNotifyHelperProcess$", "--"}, notifySentinels...)
	config := instance.Config{Workstreams: []instance.Workstream{{Name: "default", Notify: &instance.Notify{
		Schedule: instance.Schedule{Every: "1m", Actor: "instance"}, Command: cmd, Batch: &limit,
	}}}}
	loops := local.instanceLoops(config)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer close(h.finishedRound)
		supervise.Run(ctx, loops, supervise.Options{Health: h.health, Out: &h.out, Err: &h.errOut, Wait: func(ctx context.Context, _ time.Duration) error {
			select {
			case h.finishedRound <- struct{}{}:
			case <-ctx.Done():
				return ctx.Err()
			}
			select {
			case <-h.advance:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}})
	}()
	h.t.Cleanup(func() { cancel(); <-done })
}

func (h *notifyHarness) finish(wantErr error, summary string) {
	h.t.Helper()
	if _, ok := <-h.finishedRound; !ok {
		h.t.Fatal("notify loop stopped before finishing the round")
	}
	got := h.health.Snapshot().Loops[0]
	if got.Kind != "notify" || got.Name != "notify default" {
		h.t.Fatal(got)
	}
	if wantErr == nil {
		if got.State != "healthy" || got.Summary != summary || !strings.Contains(h.out.String(), " ok in ") {
			h.t.Fatalf("health: %+v; out: %s; err: %s", got, &h.out, &h.errOut)
		}
	} else if got.State != "failing" || got.LastError != wantErr.Error() || !strings.Contains(h.errOut.String(), wantErr.Error()) {
		h.t.Fatalf("health: %+v; err: %s; want %s", got, &h.errOut, wantErr)
	}
}

func (h *notifyHarness) next(mode string) {
	h.t.Helper()
	h.mode(mode)
	select {
	case h.advance <- struct{}{}:
	case <-h.loopCtx.Done():
		h.t.Fatal("notify loop stopped before starting the next round")
	}
}

func (h *notifyHarness) attempt() notifyAttempt {
	h.t.Helper()
	data, err := os.ReadFile(filepath.Join(h.dir, "attempt"))
	if err != nil {
		h.t.Fatal(err)
	}
	var attempt notifyAttempt
	if err := json.Unmarshal(data, &attempt); err != nil {
		h.t.Fatal(err)
	}
	return attempt
}

func (h *notifyHarness) events() []flow.Event {
	h.t.Helper()
	var events []flow.Event
	if err := h.client.Get(h.t.Context(), "/v1/events", &events); err != nil {
		h.t.Fatal(err)
	}
	return events
}

func (h *notifyHarness) recorded(wants []flow.WaitPair) {
	h.t.Helper()
	var recorded []flow.Event
	for _, event := range h.events() {
		if event.Type == flow.EvWaitsNotified && event.Seq > h.recordedAfter {
			recorded = append(recorded, event)
		}
	}
	if len(wants) == 0 && len(recorded) == 0 {
		return
	}
	if len(wants) == 0 || len(recorded) != 1 || recorded[0].Actor != "instance" {
		h.t.Fatalf("events: %+v", recorded)
	}
	var data api.NotifyRecordRequest
	if err := json.Unmarshal(recorded[0].Data, &data); err != nil {
		h.t.Fatal(err)
	}
	var pairs []flow.NotifiedPair
	for _, wait := range wants {
		pairs = append(pairs, flow.NotifiedPair{Wait: wait.Wait, Person: wait.Person})
	}
	if !reflect.DeepEqual(data.Waits, pairs) {
		h.t.Fatalf("recorded %+v, want %+v", data.Waits, pairs)
	}
}

func (h *notifyHarness) private(attempt notifyAttempt) {
	h.t.Helper()
	if !slices.Contains(attempt.Env, "METRONOME_WORKSTREAM=default") || !slices.Contains(attempt.Env, "METRONOME_WAITS="+attempt.InputFile) || attempt.Mode != 0600 {
		h.t.Fatal("notify file or environment missing")
	}
	if _, err := os.Stat(filepath.Dir(attempt.InputFile)); !os.IsNotExist(err) {
		h.t.Fatal("temporary notify directory was not removed", err)
	}
	for _, entry := range attempt.Env {
		key, _, _ := strings.Cut(entry, "=")
		if slices.Contains(notifyCredentialKeys, key) {
			h.t.Fatalf("credential environment key %s reached child", key)
		}
	}
	var events, health json.RawMessage
	if err := h.client.Get(h.t.Context(), "/v1/events", &events); err != nil {
		h.t.Fatal(err)
	}
	health, err := json.Marshal(h.health.Snapshot())
	if err != nil {
		h.t.Fatal(err)
	}
	secrets := slices.Clone(notifySentinels)
	for _, pair := range attempt.Waits {
		secrets = append(secrets, pair.ID)
	}
	for _, text := range []string{string(events), string(health), h.out.String(), h.errOut.String()} {
		for _, secret := range secrets {
			if strings.Contains(text, secret) {
				h.t.Fatal("notify output leaked")
			}
		}
	}
}

func TestNotifyRound(t *testing.T) {
	t.Run("delivered", func(t *testing.T) {
		h := newNotifyHarness(t)
		h.seedItems("pat", "sam")
		h.ask("I1", "pat")
		h.ask("I2", "sam")
		h.start("ok", 100)
		h.finish(nil, "notified 2 wait(s)")
		attempt := h.attempt()
		h.recorded(attempt.Waits)
		h.private(attempt)
		if !strings.Contains(h.out.String(), "notify default: round 1 ok") {
			t.Fatal(h.out.String())
		}
	})
	t.Run("empty", func(t *testing.T) {
		h := newNotifyHarness(t)
		h.start("exit", 100)
		h.finish(nil, "no waits to notify")
		if _, err := os.Stat(filepath.Join(h.dir, "attempt")); !os.IsNotExist(err) {
			t.Fatal("ran adapter for an empty batch", err)
		}
		h.recorded(nil)
	})
}

func TestNotifyRoundRecordsIssuedPairsAfterStateChanges(t *testing.T) {
	h := newNotifyHarness(t)
	h.seedItems("pat", "pat")
	h.ask("I1", "pat")
	id := h.review()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		ctx := req.Context()
		updates := []func() (flow.Result, error){
			func() (flow.Result, error) { return h.engine.SetOwner(ctx, "pat", "", "I1", "sam") },
			func() (flow.Result, error) { return h.engine.ChecksCompleted(ctx, "github", "", id, "old", false) },
			func() (flow.Result, error) {
				return h.engine.ReworkFixed(ctx, "github", "", id, "acme/app", 1, "new", "sam")
			},
		}
		for _, update := range updates {
			if _, err := update(); err != nil {
				t.Error(err)
				w.WriteHeader(500)
				return
			}
		}
		w.WriteHeader(204)
	}))
	t.Cleanup(server.Close)
	t.Setenv("EXAMPLE_NOTIFY_HOOK", server.URL)
	h.start("hook", 100)
	h.finish(nil, "notified 3 wait(s)")
	old := h.attempt().Waits
	h.recorded(old)
	h.next("exit")
	h.finish(errNotifyCommand, "")
	newWaits := h.attempt().Waits
	if len(newWaits) != 3 || newWaits[0].Wait != old[0].Wait || newWaits[0].Person != "sam" || newWaits[0].ID == old[0].ID ||
		newWaits[1].Wait == old[1].Wait || newWaits[1].Wait != newWaits[2].Wait || newWaits[1].Person != old[1].Person || newWaits[2].Person != old[2].Person {
		t.Fatalf("previous waits: %+v; next waits: %+v", old, newWaits)
	}
	h.recorded(old)
}

func TestParseThreadReport(t *testing.T) {
	wrap := func(entries string) string { return `{"delivered":[` + entries + `]}` }
	check := func(name, body string, want map[string]string) {
		t.Run(name, func(t *testing.T) {
			threads, ok := parseThreadReport([]byte(body), map[string]bool{"one": true, "two": true})
			if ok != (want != nil) || !reflect.DeepEqual(threads, want) {
				t.Fatalf("got %v, %v; want %v", threads, ok, want)
			}
		})
	}
	check("thread optional", wrap(`{"thread":"example","id":"two"},{"id":"one"}`), map[string]string{"two": "example"})
	check("no threads", wrap(`{"id":"one"},{"id":"two"}`), map[string]string{})
	check("missing receipt", wrap(`{"id":"one"}`), nil)
	check("duplicate receipt", wrap(`{"id":"one"},{"id":"one"}`), nil)
	check("unissued id", wrap(`{"id":"one"},{"id":"other"}`), nil)
	check("missing id", wrap(`{"id":"one"},{"thread":"example"}`), nil)
	check("null id", wrap(`{"id":"one"},{"id":null}`), nil)
	check("duplicate id field", wrap(`{"id":"one","id":"two"},{"id":"two"}`), nil)
	check("unknown entry field", wrap(`{"id":"one","other":1},{"id":"two"}`), nil)
	check("unknown top field", `{"delivered":[{"id":"one"},{"id":"two"}],"other":1}`, nil)
	check("duplicate top field", `{"delivered":[{"id":"one"},{"id":"two"}],"delivered":[]}`, nil)
	check("duplicate thread field", wrap(`{"id":"one","thread":"first","thread":"later"},{"id":"two"}`), nil)
	check("trailing data", wrap(`{"id":"one"},{"id":"two"}`)+` {}`, nil)
	check("legacy report", wrap(`"one","two"`), nil)
	withThread := func(token string) string { return wrap(`{"id":"one","thread":` + token + `},{"id":"two"}`) }
	max := strings.Repeat("é", 256)
	check("512 bytes", withThread(`"`+max+`"`), map[string]string{"one": max})
	check("513 bytes", withThread(`"`+max+`a"`), nil)
	check("surrogate pair and replacement", withThread(`"\ud83d\ude00\ufffd�"`), map[string]string{"one": "😀��"})
	for name, token := range map[string]string{
		"null": "null", "number": "1", "boolean": "true", "object": "{}", "array": "[]", "empty": `""`,
		"invalid UTF-8": "\"\xff\"", "lone surrogate": `"\ud800"`, "surrogate with replacements": `"�\ufffd\udc00"`,
		"newline": `"\n"`, "bell": `"\u0007"`, "DEL": `"\u007f"`, "C1": `"\u0085"`,
	} {
		check(name, withThread(token), nil)
	}
}

func TestNotifyRoundRejectsIncompleteOrInvalidReports(t *testing.T) {
	for _, mode := range []string{"exit", "malformed", "extra", "repeated", "trailing", "oversized", "duplicate", "unknown", "missing"} {
		t.Run(mode, func(t *testing.T) {
			h := newNotifyHarness(t)
			h.seedItems("pat", "sam")
			h.ask("I1", "pat")
			h.ask("I2", "sam")
			h.start(mode, 100)
			want := errNotifyReport
			if mode == "exit" {
				want = errNotifyCommand
			}
			h.finish(want, "")
			h.recorded(nil)
			first := h.attempt()
			h.private(first)
			h.next("ok")
			h.finish(nil, "notified 2 wait(s)")
			if next := h.attempt().Waits; !reflect.DeepEqual(next, first.Waits) {
				t.Fatalf("retry changed batch: %v → %v", first.Waits, next)
			}
			h.recorded(first.Waits)
		})
	}
}

func TestNotifyCappedRetry(t *testing.T) {
	for _, closed := range []bool{false, true} {
		t.Run(fmt.Sprintf("closed=%t", closed), func(t *testing.T) {
			h := newNotifyHarness(t)
			h.seedItems("pat", "pat")
			h.ask("I1", "pat")
			initial := h.must(h.engine.RecordWaitsNotified(t.Context(), "instance", "default", []flow.NotifiedPair{{Wait: "ask:F1", Person: "pat"}}))
			h.recordedAfter = initial.Events[0].Seq
			h.clock = h.clock.Add(time.Second)
			h.ask("I2", "pat")
			h.start("missing", 1)
			h.finish(errNotifyReport, "")
			first := h.attempt().Waits
			if len(first) != 1 || first[0].Wait != "ask:F2" {
				t.Fatal(first)
			}
			h.recorded(nil)
			h.must(h.engine.SetOwner(t.Context(), "pat", "", "I1", "sam"))
			if closed {
				h.must(h.engine.ResolveFlag(t.Context(), "pat", "", "F2", "Example answer"))
			}
			h.next("ok")
			h.finish(nil, "notified 1 wait(s)")
			next := h.attempt().Waits
			if len(next) != 1 || (!closed && next[0] != first[0]) || (closed && (next[0].Wait != "ask:F1" || next[0].Person != "sam")) {
				t.Fatalf("previous: %v, next: %v", first, next)
			}
			h.recorded(next)
		})
	}
}

func TestNotifyRoundRetriesFailedRecordWithoutDuplicateDelivery(t *testing.T) {
	h := newNotifyHarness(t)
	h.seedItems("pat", "sam")
	h.ask("I1", "pat")
	h.ask("I2", "sam")
	h.storage.fail.Store(true)
	h.start("ok", 100)
	h.finish(errNotifyRecord, "")
	h.recorded(nil)
	first := h.attempt().Waits
	path := filepath.Join(h.dir, "delivered")
	delivered, err := os.ReadFile(path)
	if err != nil || !slices.Equal(strings.Fields(string(delivered)), []string{first[0].ID, first[1].ID}) {
		t.Fatalf("first deliveries: %s, %v", delivered, err)
	}
	h.next("ok")
	h.finish(nil, "notified 2 wait(s)")
	if next := h.attempt().Waits; !reflect.DeepEqual(next, first) {
		t.Fatalf("retry changed batch: %v → %v", first, next)
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, delivered) {
		t.Fatalf("duplicate deliveries: %s, %v", after, err)
	}
	h.recorded(first)
}
