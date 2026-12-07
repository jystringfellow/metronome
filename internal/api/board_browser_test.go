package api_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/brand"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
	"github.com/jystringfellow/metronome/internal/supervise"
)

func boardPageFixture(t *testing.T) (*flow.Engine, *store.Memory, func() time.Time, string, []flow.BacklogItem) {
	t.Helper()
	ctx := t.Context()
	now := time.Now()
	log := store.NewMemory()
	eng, err := flow.NewEngine(ctx, flow.DefaultConfig(), log, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	ok := func(_ flow.Result, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	readyLimit := 35
	ok(eng.CreateWorkstream(ctx, "pat", "", "example", flow.PartialLimits{Ready: &readyLimit}))
	ok(eng.AddOwner(ctx, "pat", "", "example", "pat@example.com"))
	ok(eng.AddOwner(ctx, "pat", "", "example", "sam@example.com"))
	ok(eng.CreateWorkstream(ctx, "pat", "", "team", flow.PartialLimits{}))
	longLabel := strings.Repeat("a", 40)
	items := []flow.BacklogItem{
		{Ref: "ACME-1", Title: "Report", Owner: "pat", Labels: []string{"Slow", "business"}, Slices: []flow.SliceSpec{{Title: "Running report slice", Repo: "acme/app"}}},
		{Ref: "ACME-2", Title: "Export", Owner: "pat", Labels: []string{"business"}, Slices: []flow.SliceSpec{{Title: "Review export slice", Repo: "acme/app", Approvers: []string{"sam"}}}},
	}
	for number := 3; number <= 35; number++ {
		items = append(items, flow.BacklogItem{Ref: fmt.Sprintf("ACME-%d", number), Title: fmt.Sprintf("Ready item %d", number), Owner: "pat", Labels: []string{longLabel}})
	}
	items[2].Labels = []string{"business"}
	items[3].Title = "Update the documentation and onboarding guide for the workstream status reporting tool"
	ok(eng.SyncBacklog(ctx, "pat", "", "example", items))
	for _, id := range []string{"I1", "I2"} {
		ok(eng.StartPlan(ctx, "pat", "", "example", id))
		if id == "I2" {
			ok(eng.ProposePlan(ctx, "planner", "", id, items[1].Slices, "merger"))
		}
		ok(eng.ApprovePlan(ctx, "pat", "", id, nil))
	}
	items = items[:32]
	ok(eng.IntakeBacklog(ctx, "pat", "", "example", items))
	ok(eng.Claim(ctx, "pat", "", "laptop", "example", "I1.1"))
	ok(eng.Assign(ctx, "pat@example.com", "", "I1", "platform<example>"))
	ok(eng.Claim(ctx, "pat", "", "laptop", "example", "I2.1"))
	ok(eng.Submit(ctx, "pat", "", "R2", "export"))
	ok(eng.PROpened(ctx, "pat", "", "I2.1", "acme/app", 7, "abcdef0"))
	ok(eng.ChecksCompleted(ctx, "pat", "", "I2.1", "abcdef0", true))
	ok(eng.ReadyForReview(ctx, "pat", "", "I2.1"))
	ok(eng.PRApproved(ctx, "github", "", "I2.1", "abcdef0", "sam"))
	ok(eng.MergeReadiness(ctx, "github", "", "I2.1", "acme/app", 7, "abcdef0", "", true, ""))
	ok(eng.RaiseFlag(ctx, "pat", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Which format?", "lee"))
	ok(eng.SyncBacklog(ctx, "pat", "", "team", []flow.BacklogItem{
		{Ref: "TEAM-1", Title: "Team-only work", Owner: "sam", Slices: []flow.SliceSpec{{Title: "Team-only slice", Repo: "acme/app"}}},
		{Ref: "TEAM-2", Title: "Proposed <example>", Owner: "pat"},
	}))
	ok(eng.StartPlan(ctx, "sam", "", "team", "I36"))
	ok(eng.ApprovePlan(ctx, "sam", "", "I36", nil))
	planningClaim, err := eng.ClaimPlan(ctx, "pat", "", "laptop", "team", "I37")
	ok(planningClaim, err)
	planner, err := eng.RunGrant(planningClaim.RunToken)
	if err != nil {
		t.Fatal(err)
	}
	ok(eng.ProposePlanForRun(flow.WithRunGrant(ctx, planner), "pat", "", planner.RunID, "I37", []flow.SliceSpec{{Title: "Proposed slice", Repo: "acme/app"}}))
	ok(eng.SyncBacklog(ctx, "pat", "", "default", []flow.BacklogItem{
		{Ref: "DEFAULT-1", Title: "Default Ready one", Owner: "pat"},
		{Ref: "DEFAULT-2", Title: "Default Ready two", Owner: "pat", PRs: []string{"acme/app#32"}, PRsComplete: true, Takeover: &flow.Takeover{Assignee: "pat", State: "Active"}},
		{Ref: "DEFAULT-3", Title: "Adopt existing report", Owner: "pat", PRs: []string{"acme/app#33"}},
	}))
	ok(eng.ObservePRs(ctx, "github", "", flow.PRObservationRequest{ItemID: "I39", Check: 1,
		Observations: []flow.PRObservation{{Ref: "acme/app#32", State: "MERGED", UpdatedAt: now}}}))
	zero, one := 0, 1
	ok(eng.CreateWorkstream(ctx, "pat", "", "saturated", flow.PartialLimits{Execute: &zero}))
	ok(eng.SyncBacklog(ctx, "pat", "", "saturated", []flow.BacklogItem{
		{Ref: "SAT-1", Title: "Queued", Owner: "pat", Slices: []flow.SliceSpec{{Title: "Queued slice", Repo: "acme/app"}}},
		{Ref: "SAT-2", Title: "Ready", Owner: "pat"},
	}))
	ok(eng.StartPlan(ctx, "pat", "", "saturated", "I41"))
	ok(eng.ApprovePlan(ctx, "pat", "", "I41", nil))
	ok(eng.SetWorkstreamLimits(ctx, "pat", "", "saturated", flow.PartialLimits{Plan: &zero}))
	ok(eng.CreateWorkstream(ctx, "pat", "", "capacity", flow.PartialLimits{Review: &one}))
	ok(eng.SyncBacklog(ctx, "pat", "", "capacity", []flow.BacklogItem{
		{Ref: "CAP-1", Title: "Mixed slice capacity", Owner: "pat", Slices: []flow.SliceSpec{
			{Title: "Unreserved sibling", Repo: "acme/app"}, {Title: "Reserved sibling", Repo: "acme/app"},
		}},
		{Ref: "CAP-2", Title: "Needs a reservation", Owner: "pat", Slices: []flow.SliceSpec{{Title: "Needs Review", Repo: "acme/app"}}},
	}))
	for _, id := range []string{"I43", "I44"} {
		ok(eng.StartPlan(ctx, "pat", "", "capacity", id))
		ok(eng.ApprovePlan(ctx, "pat", "", id, nil))
	}
	reservation, err := eng.Claim(ctx, "pat", "", "worker", "capacity", "I43.2")
	ok(reservation, err)
	claim, found := flow.ClaimFrom(reservation)
	if !found {
		t.Fatal("fixture is missing a Review reservation")
	}
	ok(eng.ReleaseRun(ctx, "pat", "", claim.RunID))
	now = now.Add(-20 * time.Minute)
	ok(eng.Claim(ctx, "sam", "", "team-runner", "team", "I36.1"))
	var answerFlag string
	eng.View(func(state *flow.State) {
		if state.StageUsage("default").Ready != 3 || state.StageUsage("example").Ready != 30 || state.StageUsage("example").Execute != 1 || state.StageUsage("team").Execute != 1 || state.StageUsage("team").Plan != 1 {
			t.Fatalf("unexpected fixture usage: %+v", state.WorkstreamViews())
		}
		for _, flag := range state.Inbox("lee") {
			if flag.Question == "Which format?" {
				answerFlag = flag.ID
			}
		}
	})
	if answerFlag == "" {
		t.Fatal("fixture is missing its answer flag")
	}
	return eng, log, func() time.Time { return now }, answerFlag, items
}

func boardPageHealth(ctx context.Context, clock func() time.Time) *supervise.Health {
	health := supervise.NewHealth(clock, nil)
	loops := []supervise.Loop{
		{Name: "intake default", Workstream: "default", Kind: "intake", Every: time.Minute, Round: func(ctx context.Context) error {
			supervise.ReporterFrom(ctx).Summarize("added 2 items")
			return nil
		}},
		{Name: "intake team", Workstream: "team", Kind: "intake", Every: time.Minute, Round: func(context.Context) error {
			return errors.New("exit 1 <b>bold</b>")
		}},
		{Name: "dispatch team/laptop", Workstream: "team", Kind: "dispatch", Target: "laptop", Stage: "execute", Every: time.Minute, Round: func(ctx context.Context) error {
			supervise.ReporterFrom(ctx).Stopped(errors.New("failed runs"))
			return nil
		}},
	}
	health.Register(append(loops, supervise.Loop{Name: "publish team/board", Workstream: "team", Kind: "publish", Target: "board"}))
	supervise.Run(ctx, loops, supervise.Options{
		Health: health, Now: clock, Wait: func(context.Context, time.Duration) error { return context.Canceled },
	})
	return health
}

func planGateFixture(t *testing.T) *flow.Engine {
	t.Helper()
	ctx := t.Context()
	eng, err := flow.NewEngine(ctx, flow.DefaultConfig(), store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	ok := func(_ flow.Result, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ok(eng.CreateWorkstream(ctx, "pat", "", "example", flow.PartialLimits{}))
	tier := 1
	ok(eng.SyncBacklog(ctx, "pat", "", "example", []flow.BacklogItem{
		{Ref: "ACME-1", Title: "Export", Owner: "pat", PredictedTier: &tier},
		{Ref: "ACME-2", Title: "Import", Owner: "metronome", PredictedTier: &tier},
	}))
	ok(eng.StartPlan(ctx, "metronome", "", "example", "I2"))
	ok(eng.ProposePlan(ctx, "planner", "", "I2", []flow.SliceSpec{{Title: "Import CSV", Repo: "acme/app"}}, "metronome"))
	ok(eng.ApprovePlan(ctx, "metronome", "", "I2", nil))
	ok(eng.SetPlanGate(ctx, "pat", "", "example", flow.PlanGate{Approval: "human_from_tier", HumanFromTier: 2}))
	claim, err := eng.ClaimPlan(ctx, "planner", "", "laptop", "example", "I1")
	ok(claim, err)
	grant, err := eng.RunGrant(claim.RunToken)
	if err != nil {
		t.Fatal(err)
	}
	ok(eng.ProposeRunPlan(flow.WithRunGrant(ctx, grant), "planner", "", "R1", "I1", []flow.SliceSpec{{Title: "Export CSV", Repo: "acme/app"}},
		[]flow.PlanDecision{{Question: "Which format?", Assumed: "CSV", Affects: []int{1}}}))
	return eng
}

func planGatePRFixture(t *testing.T) *flow.Engine {
	t.Helper()
	eng := planGateFixture(t)
	boardRequireResult(t)(eng.PROpened(t.Context(), "github", "", "I1.1", "acme/app", 12, "export-csv"))
	return eng
}

func mergeHandoffFixture(t *testing.T) *flow.Engine {
	t.Helper()
	ctx := t.Context()
	eng, err := flow.NewEngine(ctx, flow.DefaultConfig(), store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	ok := func(_ flow.Result, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ok(eng.SyncBacklog(ctx, "pat", "", "", []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat"}}))
	ok(eng.StartPlan(ctx, "pat", "", "", "I1"))
	ok(eng.ProposePlan(ctx, "pat", "", "I1", []flow.SliceSpec{
		{Title: "Export endpoint", Repo: "acme/app"}, {Title: "Export docs", Repo: "acme/app"},
	}, "merger"))
	tier := 1
	ok(eng.ApprovePlan(ctx, "merger", "", "I1", &tier))
	for i := 1; i <= 2; i++ {
		sliceID := fmt.Sprintf("I1.%d", i)
		branch := fmt.Sprintf("export-%d", i)
		result, err := eng.Claim(ctx, "dev", "", "runner", "", sliceID)
		ok(result, err)
		claim, found := flow.ClaimFrom(result)
		if !found {
			t.Fatalf("no claim for %s", sliceID)
		}
		ok(eng.Submit(ctx, "dev", "", claim.RunID, branch))
		ok(eng.PROpened(ctx, "github", "", sliceID, "acme/app", i+6, branch))
		ok(eng.ChecksCompleted(ctx, "github", "", sliceID, branch, true))
		ok(eng.ReadyForReview(ctx, "github", "", sliceID))
		ok(eng.PRApproved(ctx, "github", "", sliceID, branch, "rev"))
	}
	ok(eng.MergeReadiness(ctx, "github", "", "I1.1", "acme/app", 7, "export-1", "", true, ""))
	ok(eng.MergeReadiness(ctx, "github", "", "I1.2", "acme/app", 8, "export-2", "", true, ""))

	return eng
}

func themedBoardFixture(t *testing.T) *brand.Assets {
	t.Helper()
	dir := t.TempDir()
	const logo = `<svg xmlns="http://www.w3.org/2000/svg" width="32" height="32"><circle cx="16" cy="16" r="15"/></svg>`
	const theme = `:root { --accent-text: #005648; --font: monospace; }
@media (prefers-color-scheme: dark) { :root { --accent-text: #adf6e5; } }`
	for file, data := range map[string]string{"logo.svg": logo, "dark.svg": logo, "theme.css": theme} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	icon, err := os.Create(filepath.Join(dir, "icon.png"))
	if err != nil {
		t.Fatal(err)
	}
	encodeErr := png.Encode(icon, image.NewRGBA(image.Rect(0, 0, 16, 16)))
	if err := icon.Close(); encodeErr != nil || err != nil {
		t.Fatal(encodeErr, err)
	}
	name := "Acme Delivery"
	assets, err := brand.Load(&brand.Config{Name: &name, Logo: "logo.svg", LogoDark: "dark.svg", Favicon: "icon.png", Theme: "theme.css"}, dir)
	if err != nil {
		t.Fatal(err)
	}
	return assets
}

type boardCDPMessage struct {
	ID     int             `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  json.RawMessage `json:"error"`
}

type boardBrowser struct {
	t                 *testing.T
	origin            string
	scheme            string
	reducedMotionOn   bool
	session           string
	id                int
	input             *os.File
	output            <-chan boardCDPMessage
	errors            errorAllowance
	observe           func(boardCDPMessage)
	read              func(boardCDPMessage)
	highestResponseID atomic.Int64
	shutdownErr       error
}

func newBoardBrowser(t *testing.T, browser, origin string) *boardBrowser {
	t.Helper()
	b, err := newBoardBrowserWith(t, browser, origin, boardBrowserOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

type boardBrowserOptions struct {
	lossless bool
	observe  func(boardCDPMessage)
	// read runs on the lossless reader goroutine and must be cheap and goroutine-safe.
	read func(boardCDPMessage)
}

func newBoardBrowserWith(t *testing.T, browser, origin string, options boardBrowserOptions) (*boardBrowser, error) {
	t.Helper()
	readCommands, sendCommands, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	t.Cleanup(func() { sendCommands.Close(); readCommands.Close() })
	readMessages, sendMessages, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	t.Cleanup(func() { readMessages.Close(); sendMessages.Close() })
	args := []string{"--headless", "--remote-debugging-pipe", "--no-first-run", "--disable-background-networking",
		"--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1, EXCLUDE localhost", "--user-data-dir=" + t.TempDir()}
	if os.Geteuid() == 0 {
		args = append(args, "--no-sandbox")
	}
	cmd := exec.Command(browser, append(args, "about:blank")...)
	cmd.ExtraFiles = []*os.File{readCommands, sendMessages}
	browserLog, err := os.CreateTemp(t.TempDir(), "chromium-")
	if err != nil {
		return nil, err
	}
	defer browserLog.Close()
	cmd.Stderr = browserLog
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	readCommands.Close()
	sendMessages.Close()
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	b := &boardBrowser{t: t, origin: origin, input: sendCommands, observe: options.observe, read: options.read}
	if options.lossless {
		b.startLosslessReader(readMessages, cmd, exited)
	} else {
		b.startLegacyReader(readMessages, cmd, exited, browserLog.Name())
	}
	call := func(method string, params any, session bool) (json.RawMessage, error) {
		if options.observe == nil {
			return b.call(method, params, session), nil
		}
		return b.tryCall(method, params, session)
	}
	target, err := call("Target.createTarget", map[string]string{"url": "about:blank"}, false)
	if err != nil {
		return b, err
	}
	var created struct{ TargetID string }
	if err := json.Unmarshal(target, &created); err != nil {
		return b, fmt.Errorf("decode Chromium response %s: %v", target, err)
	}
	attachedRaw, err := call("Target.attachToTarget", map[string]any{"targetId": created.TargetID, "flatten": true}, false)
	if err != nil {
		return b, err
	}
	var attached struct{ SessionID string }
	if err := json.Unmarshal(attachedRaw, &attached); err != nil {
		return b, fmt.Errorf("decode Chromium response %s: %v", attachedRaw, err)
	}
	b.session = attached.SessionID
	for _, method := range []string{"Runtime.enable", "Page.enable", "Log.enable"} {
		if _, err := call(method, nil, true); err != nil {
			return b, err
		}
	}
	return b, nil
}

func (b *boardBrowser) startLegacyReader(readMessages *os.File, cmd *exec.Cmd, exited <-chan error, logPath string) {
	t := b.t
	messages := make(chan boardCDPMessage, 32)
	b.output = messages
	done := make(chan struct{})
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		defer close(messages)
		reader := bufio.NewReader(readMessages)
		for {
			raw, err := reader.ReadBytes(0)
			if err != nil {
				return
			}
			var message boardCDPMessage
			if err := json.Unmarshal(raw[:len(raw)-1], &message); err != nil {
				t.Errorf("Chromium message: %v", err)
				return
			}
			if b.observe != nil {
				b.noteResponse(message)
			}
			select {
			case messages <- message:
			case <-done:
				return
			}
		}
	}()
	t.Cleanup(func() {
		b.send("Browser.close", nil, false)
		select {
		case err := <-exited:
			if err != nil {
				t.Errorf("Chromium exit: %v", err)
			}
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-exited
			t.Error("Chromium did not exit after Browser.close")
		}
		close(done)
		readMessages.Close()
		<-readerDone
		for message := range messages {
			b.checkEvent(message)
		}
		if missing := b.errors.missing(); len(missing) != 0 {
			t.Errorf("missing Chromium error entries: %v", missing)
		}
		if t.Failed() {
			if log, err := os.ReadFile(logPath); err == nil {
				t.Logf("Chromium stderr:\n%s", log)
			}
		}
	})
}

func (b *boardBrowser) noteResponse(message boardCDPMessage) {
	if id := int64(message.ID); id > b.highestResponseID.Load() {
		b.highestResponseID.Store(id)
	}
}

func (b *boardBrowser) startLosslessReader(pipe *os.File, cmd *exec.Cmd, exited <-chan error) {
	output := make(chan boardCDPMessage)
	b.output = output
	queue := []boardCDPMessage(nil)
	ready := sync.NewCond(&sync.Mutex{})
	finished := false
	var readerErr error
	go func() {
		defer func() {
			ready.L.Lock()
			finished = true
			ready.Signal()
			ready.L.Unlock()
		}()
		reader := bufio.NewReader(pipe)
		for {
			raw, err := reader.ReadBytes(0)
			if err != nil {
				if !errors.Is(err, io.EOF) || len(raw) != 0 {
					readerErr = err
				}
				return
			}
			var message boardCDPMessage
			if err := json.Unmarshal(raw[:len(raw)-1], &message); err != nil {
				readerErr = err
				return
			}
			ready.L.Lock()
			queue = append(queue, message)
			b.noteResponse(message)
			if b.read != nil {
				b.read(message)
			}
			ready.Signal()
			ready.L.Unlock()
		}
	}()
	go func() {
		defer close(output)
		for {
			ready.L.Lock()
			for len(queue) == 0 && !finished {
				ready.Wait()
			}
			if len(queue) == 0 {
				ready.L.Unlock()
				return
			}
			batch := queue
			queue = nil
			ready.L.Unlock()
			for _, message := range batch {
				output <- message
			}
		}
	}()
	b.t.Cleanup(func() {
		_ = b.input.SetWriteDeadline(time.Now().Add(time.Second))
		b.shutdownErr = b.send("Browser.close", nil, false)
		wait := time.NewTimer(5 * time.Second)
		defer wait.Stop()
		deadline := wait.C
		messages := b.output
		for exited != nil || messages != nil {
			select {
			case err := <-exited:
				b.shutdownErr = errors.Join(b.shutdownErr, err)
				exited = nil
				wait.Reset(5 * time.Second)
				deadline = wait.C
			case message, open := <-messages:
				if open {
					b.checkEvent(message)
				} else {
					messages = nil
				}
			case <-deadline:
				deadline = nil
				if exited != nil {
					_ = cmd.Process.Kill()
					b.shutdownErr = errors.Join(b.shutdownErr, errors.New("Chromium did not exit after Browser.close"))
				} else {
					_ = pipe.Close()
					b.shutdownErr = errors.Join(b.shutdownErr, errors.New("Chromium pipe did not reach EOF"))
				}
			}
		}
		b.shutdownErr = errors.Join(b.shutdownErr, readerErr)
	})
}

func (b *boardBrowser) decode(raw json.RawMessage, dst any) {
	b.t.Helper()
	if err := json.Unmarshal(raw, dst); err != nil {
		b.t.Fatalf("decode Chromium response %s: %v", raw, err)
	}
}

func (b *boardBrowser) send(method string, params any, session bool) error {
	b.id++
	msg := map[string]any{"id": b.id, "method": method}
	if params != nil {
		msg["params"] = params
	}
	if session {
		msg["sessionId"] = b.session
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	_, err = b.input.Write(append(raw, 0))
	return err
}

func (b *boardBrowser) checkEvent(message boardCDPMessage) {
	if b.observe != nil {
		b.observe(message)
		return
	}
	switch message.Method {
	case "Runtime.exceptionThrown":
		b.t.Errorf("Chromium exception: %s", message.Params)
	case "Runtime.consoleAPICalled":
		var details struct{ Type string }
		b.decode(message.Params, &details)
		if details.Type == "error" {
			b.t.Errorf("Chromium %s: %s", message.Method, message.Params)
		}
	case "Log.entryAdded":
		var details struct{ Entry browserLogEntry }
		b.decode(message.Params, &details)
		if details.Entry.Level != "error" {
			return
		}
		entry, ok := details.Entry.httpError()
		if !ok || b.errors.observe(entry) != nil {
			b.t.Errorf("unexpected Chromium error: %s", message.Params)
		}
	}
}

func (b *boardBrowser) allowErrors(entries ...browserErrorEntry) {
	b.errors.remaining = append(b.errors.remaining, entries...)
}

func (b *boardBrowser) allowOptionalErrors(entries ...browserErrorEntry) {
	b.errors.optional = append(b.errors.optional, entries...)
}

func (b *boardBrowser) extraHeaders(headers map[string]string) {
	b.call("Network.enable", nil, true)
	b.call("Network.setExtraHTTPHeaders", map[string]any{"headers": headers}, true)
}

func (b *boardBrowser) call(method string, params any, session bool) json.RawMessage {
	b.t.Helper()
	result, err := b.tryCall(method, params, session)
	if err != nil {
		b.t.Fatalf("%v", err)
	}
	return result
}

func (b *boardBrowser) sendOnly(method string, params any) (int, error) {
	err := b.sendUntil(method, params, true, time.Now().Add(10*time.Second))
	return b.id, err
}

func (b *boardBrowser) sendUntil(method string, params any, session bool, until time.Time) error {
	_ = b.input.SetWriteDeadline(until)
	err := b.send(method, params, session)
	_ = b.input.SetWriteDeadline(time.Time{})
	return err
}

func (b *boardBrowser) tryCall(method string, params any, session bool) (json.RawMessage, error) {
	return b.tryCallUntil(method, params, session, time.Now().Add(10*time.Second))
}

type boardCDPTimeout struct{ method string }

func (err boardCDPTimeout) Error() string { return "Chromium " + err.method + " timed out" }
func (err boardCDPTimeout) Unwrap() error { return context.DeadlineExceeded }

func (b *boardBrowser) tryCallUntil(method string, params any, session bool, until time.Time) (json.RawMessage, error) {
	if !until.After(time.Now()) {
		return nil, boardCDPTimeout{method}
	}
	var err error
	if b.observe != nil {
		err = b.sendUntil(method, params, session, until)
	} else {
		err = b.send(method, params, session)
	}
	if err != nil {
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return nil, boardCDPTimeout{method}
		}
		return nil, fmt.Errorf("Chromium %s: %w", method, err)
	}
	deadline := time.NewTimer(time.Until(until))
	defer deadline.Stop()
	for {
		select {
		case message, open := <-b.output:
			if !open {
				return nil, fmt.Errorf("Chromium %s: %w", method, io.EOF)
			}
			b.checkEvent(message)
			if message.ID == b.id {
				if message.Error != nil {
					return nil, fmt.Errorf("Chromium %s: %s", method, message.Error)
				}
				return message.Result, nil
			}
		case <-deadline.C:
			return nil, boardCDPTimeout{method}
		}
	}
}

func (b *boardBrowser) eval(expression string) json.RawMessage {
	b.t.Helper()
	value, err := b.tryEval(expression)
	if err != nil {
		b.t.Fatalf("%v", err)
	}
	return value
}

func (b *boardBrowser) tryEval(expression string) (json.RawMessage, error) {
	return b.tryEvalUntil(expression, time.Now().Add(10*time.Second))
}

func (b *boardBrowser) tryEvalUntil(expression string, until time.Time) (json.RawMessage, error) {
	var result struct {
		Result           struct{ Value json.RawMessage }
		ExceptionDetails json.RawMessage
	}
	raw, err := b.tryCallUntil("Runtime.evaluate", map[string]any{"expression": expression, "returnByValue": true, "awaitPromise": true}, true, until)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("decode Chromium response %s: %v", raw, err)
	}
	if result.ExceptionDetails != nil {
		return nil, fmt.Errorf("Chromium evaluate %s: %s", expression, result.ExceptionDetails)
	}
	return result.Result.Value, nil
}

func (b *boardBrowser) dom() string {
	var dom string
	b.decode(b.eval("document.documentElement.outerHTML"), &dom)
	return dom
}

func (b *boardBrowser) check(expression string) {
	b.t.Helper()
	if string(b.eval("Promise.resolve("+expression+").then(Boolean)")) != "true" {
		b.t.Fatalf("browser check failed: %s\n%s", expression, b.dom())
	}
}

func (b *boardBrowser) waitFor(expression string) {
	b.t.Helper()
	if err := b.tryWaitFor(expression, 10*time.Second); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			b.t.Fatalf("browser timed out waiting for %s\n%s", expression, b.dom())
		}
		b.t.Fatalf("%v", err)
	}
}

func (b *boardBrowser) tryWaitFor(expression string, timeout time.Duration) error {
	until := time.Now().Add(timeout)
	for time.Now().Before(until) {
		raw, err := b.tryEvalUntil("Boolean("+expression+")", until)
		if errors.Is(err, context.DeadlineExceeded) {
			break
		}
		if err != nil {
			return err
		}
		if string(raw) == "true" {
			return nil
		}
		time.Sleep(min(50*time.Millisecond, time.Until(until)))
	}
	return fmt.Errorf("browser timed out waiting for %s: %w", expression, context.DeadlineExceeded)
}

func (b *boardBrowser) open(path string) {
	b.t.Helper()
	b.navigate(path)
	b.waitFor(`document.getElementById('updated')?.textContent.startsWith('Last updated')`)
}

func (b *boardBrowser) navigate(path string) {
	b.t.Helper()
	previous := b.eval(`performance.timeOrigin`)
	b.call("Page.navigate", map[string]string{"url": b.origin + path}, true)
	b.waitFor(`performance.timeOrigin !== ` + string(previous) + ` && location.href === ` + strconv.Quote(b.origin+path))
}

func (b *boardBrowser) focus(selector string) {
	b.t.Helper()
	b.eval(`document.querySelector(` + strconv.Quote(selector) + `).focus()`)
}

func (b *boardBrowser) key(key string) {
	b.t.Helper()
	modifiers := 0
	if key == "Shift+Tab" {
		modifiers = 8
	}
	if err := b.keyWith(strings.TrimPrefix(key, "Shift+"), modifiers, time.Now().Add(10*time.Second)); err != nil {
		b.t.Fatalf("%v", err)
	}
}

func (b *boardBrowser) keyWith(key string, modifiers int, until time.Time) error {
	code := key
	switch key {
	case "/":
		code = "Slash"
	case "a":
		code = "KeyA"
	}
	keys := map[string]int{"Tab": 9, "Enter": 13, "Escape": 27, "ArrowLeft": 37, "ArrowUp": 38, "ArrowRight": 39, "ArrowDown": 40, "/": 191, "a": 65, "Backspace": 8, "Home": 36, "End": 35}
	params := map[string]any{"key": key, "code": code, "windowsVirtualKeyCode": keys[key], "type": "keyDown"}
	if modifiers != 0 {
		params["modifiers"] = modifiers
	}
	if _, err := b.tryCallUntil("Input.dispatchKeyEvent", params, true, until); err != nil {
		return err
	}
	params["type"] = "keyUp"
	_, err := b.tryCallUntil("Input.dispatchKeyEvent", params, true, until)
	return err
}

func (b *boardBrowser) typeText(text string) {
	b.t.Helper()
	b.call("Input.insertText", map[string]string{"text": text}, true)
}

func (b *boardBrowser) click(selector string) {
	b.t.Helper()
	var point struct{ X, Y float64 }
	b.decode(b.eval(`(() => {
		const node = document.querySelector(`+strconv.Quote(selector)+`);
		node.scrollIntoView({block:'center'});
		const rect = node.getBoundingClientRect();
		return {x:rect.x + rect.width / 2, y:rect.y + rect.height / 2};
	})()`), &point)
	params := map[string]any{"x": point.X, "y": point.Y, "button": "left", "clickCount": 1, "type": "mousePressed"}
	b.call("Input.dispatchMouseEvent", params, true)
	params["type"] = "mouseReleased"
	b.call("Input.dispatchMouseEvent", params, true)
}

func (b *boardBrowser) viewport(width, height int) {
	b.t.Helper()
	b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": width, "height": height, "deviceScaleFactor": 1, "mobile": false}, true)
}

func (b *boardBrowser) media(scheme string) {
	b.t.Helper()
	b.scheme = scheme
	b.emulateMedia()
}

func (b *boardBrowser) reducedMotion(on bool) {
	b.t.Helper()
	b.reducedMotionOn = on
	b.emulateMedia()
}

func (b *boardBrowser) emulateMedia() {
	b.t.Helper()
	scheme := b.scheme
	if scheme == "" {
		scheme = "light"
	}
	motion := "no-preference"
	if b.reducedMotionOn {
		motion = "reduce"
	}
	b.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{
		{"name": "prefers-color-scheme", "value": scheme},
		{"name": "prefers-reduced-motion", "value": motion},
	}}, true)
}

// waitAcross waits for expression while the page may be navigating, so an evaluation that fails because the
// document is being replaced is retried instead of failing the test.
func (b *boardBrowser) waitAcross(expression string) {
	b.t.Helper()
	until := time.Now().Add(15 * time.Second)
	var last error
	for time.Now().Before(until) {
		raw, err := b.tryEvalUntil("Boolean("+expression+")", until)
		if err == nil && string(raw) == "true" {
			return
		}
		if errors.Is(err, context.DeadlineExceeded) {
			break
		}
		if err != nil {
			last = err
		}
		time.Sleep(min(50*time.Millisecond, time.Until(until)))
	}
	b.t.Fatalf("browser timed out waiting for %s (last error: %v)", expression, last)
}

// reload reloads the page and waits until a new document has loaded.
func (b *boardBrowser) reload() {
	b.t.Helper()
	previous := b.eval(`performance.timeOrigin`)
	b.call("Page.reload", map[string]any{}, true)
	b.waitAcross(`performance.timeOrigin !== ` + string(previous) + ` && document.readyState !== 'loading'`)
}

// sessionStorage returns the tab's sessionStorage value for key, or nil when it is absent.
func (b *boardBrowser) sessionStorage(key string) *string {
	b.t.Helper()
	var value *string
	b.decode(b.eval(`sessionStorage.getItem(`+strconv.Quote(key)+`)`), &value)
	return value
}

// setSessionCookie installs a board session cookie as the service would set it: HttpOnly and SameSite=Strict.
func (b *boardBrowser) setSessionCookie(name, value string) {
	b.t.Helper()
	b.call("Network.setCookie", map[string]any{"name": name, "value": value, "url": b.origin + "/", "path": "/",
		"httpOnly": true, "sameSite": "Strict"}, true)
	var cookies struct {
		Cookies []struct{ Name, Value, SameSite string }
	}
	b.decode(b.call("Network.getCookies", map[string]any{"urls": []string{b.origin}}, true), &cookies)
	for _, cookie := range cookies.Cookies {
		if cookie.Name == name && cookie.Value == value && cookie.SameSite == "Strict" {
			return
		}
	}
	b.t.Fatalf("Chromium did not keep session cookie %s: %+v", name, cookies.Cookies)
}
