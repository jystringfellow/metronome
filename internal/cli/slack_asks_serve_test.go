package cli_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/oidc/oidctest"
	"github.com/jystringfellow/metronome/internal/store"
	"github.com/jystringfellow/metronome/internal/supervise"
)

func TestServeConfigSlackAsks(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	db, config := filepath.Join(dir, "events.db"), filepath.Join(dir, "instance.json")
	st, err := store.OpenSQLite(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	cfg := flow.DefaultConfig()
	cfg.Operators = []string{"pat"}
	eng, err := flow.NewEngine(ctx, cfg, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	must := func(result flow.Result, err error) flow.Result {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	tier := 2
	must(eng.SyncBacklog(ctx, "pat", "", "", []flow.BacklogItem{
		{Ref: "ACME-1", Title: "Export <files>", Owner: "pat", PredictedTier: &tier},
		{Ref: "ACME-2", Title: "Deploy", Owner: "pat", PredictedTier: &tier},
		{Ref: "ACME-3", Title: "Review only", Owner: "pat"},
		{Ref: "ACME-4", Title: "Generic wait only", Owner: "pat"},
	}))
	openPR := func(item string, number int, approvers ...string) string {
		t.Helper()
		must(eng.StartPlan(ctx, "pat", "", "", item))
		must(eng.ProposePlan(ctx, "planner", "", item, []flow.SliceSpec{{Title: "Implement", Repo: "acme/app", Approvers: approvers}}, ""))
		must(eng.ApprovePlan(ctx, "pat", "", item, nil))
		claim, ok := flow.ClaimFrom(must(eng.Claim(ctx, "builder", "", "builder", "", item+".1")))
		if !ok {
			t.Fatal("missing claim")
		}
		must(eng.Submit(ctx, "builder", "", claim.RunID, "feature"))
		must(eng.PROpened(ctx, "github", "", claim.SliceID, "acme/app", number, "abc"))
		must(eng.ChecksCompleted(ctx, "github", "", claim.SliceID, "abc", true))
		must(eng.ReadyForReview(ctx, "github", "", claim.SliceID))
		return claim.SliceID
	}
	generic := openPR("I1", 1)
	release := openPR("I2", 2)
	must(eng.PRApproved(ctx, "github", "", release, "abc", "pat"))
	must(eng.PRMerged(ctx, "github", "", release, ""))
	claim, ok := flow.ReleaseClaimFrom(must(eng.ClaimRelease(ctx, "pat", "", flow.ReleaseClaimRequest{Runner: "deploy", Item: "I2"})))
	if !ok {
		t.Fatal("missing release claim")
	}
	must(eng.ReportRelease(ctx, "pat", "", claim.RunID, flow.ReleaseReport{Outcome: "released", Summary: "Deployed", Evidence: "https://example.com/deployments/2"}))
	ineligible := openPR("I3", 3, "Sam")
	reviewOnly := openPR("I4", 4)
	item := flow.Subject{Kind: flow.SubjectItem, ID: "I1"}
	slice := flow.Subject{Kind: flow.SubjectSlice, ID: generic}
	preview := "Need <!here> " + strings.Repeat("界", 155) + strings.Repeat(" question", 12) + " end-sentinel"
	for _, ask := range []flow.AskType{flow.AskDecide, flow.AskAnswer, flow.AskApprove, flow.AskVerify} {
		subject := slice
		if ask == flow.AskApprove {
			subject = item
		}
		must(eng.RaiseFlag(ctx, "pat", "", subject, ask, preview, ""))
	}
	reviewers := []string{"ai"}
	must(eng.SetReviewSettings(ctx, "pat", "", flow.DefaultWorkstream, flow.PartialReviewSettings{RequiredAIReviewers: &reviewers}))
	must(eng.HumanReviewNeeded(ctx, "github", "", flow.HumanReviewRaise{
		SliceID: generic, Repo: "acme/app", Number: 1, HeadSHA: "abc", Reviewers: reviewers,
	}))
	var hasReviewWait, hasIneligibleWait, hasReviewOnlyWait bool
	eng.View(func(s *flow.State) {
		for _, wait := range s.Waits(flow.DefaultWorkstream) {
			if wait.ItemID == "I4" && wait.Kind == "ask" {
				t.Fatal("generic review wait fixture unexpectedly has an open ask")
			}
			hasReviewWait = hasReviewWait || wait.SliceID == generic && strings.HasPrefix(wait.Wait, "review:")
			hasIneligibleWait = hasIneligibleWait || wait.SliceID == ineligible && wait.Person == "Sam" && strings.HasPrefix(wait.Wait, "review:")
			hasReviewOnlyWait = hasReviewOnlyWait || wait.SliceID == reviewOnly && wait.Person == "pat" && strings.HasPrefix(wait.Wait, "review:")
		}
	})
	if !hasReviewWait || !hasIneligibleWait || !hasReviewOnlyWait {
		t.Fatal("fixture needs generic review waits for eligible and ineligible recipients")
	}
	mergeAsk, _ := json.Marshal(map[string]any{"flag_id": "F-merge", "subject": slice, "ask": flow.AskMerge, "owner": "pat", "question": "GitHub pending"})
	if _, err := st.Append(ctx, []flow.Event{{ID: "seed-merge", Type: flow.EvFlagRaised, At: time.Now(), Actor: "pat", Data: mergeAsk}}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Append(ctx, []flow.Event{{ID: "seed-unowned", Type: flow.EvFlagRaised, At: time.Now(), Actor: "pat",
		Data: json.RawMessage(`{"flag_id":"F-unowned","subject":{"kind":"item","id":"I1"},"ask":"decide","question":"Nobody"}`)}}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Append(ctx, []flow.Event{
		{ID: "seed-opt-out", Type: flow.EvPersonSettingSet, At: time.Now(), Actor: "Sam", Data: json.RawMessage(`{"person":"Sam","notify_slack":{"mode":"off"}}`)},
		{ID: "seed-ineligible", Type: flow.EvFlagRaised, At: time.Now(), Actor: "pat", Data: json.RawMessage(`{"flag_id":"F-ineligible","subject":{"kind":"item","id":"I3"},"ask":"decide","owner":"Sam","question":"Invalid actor"}`)},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	const secret = "slack-ask-test-token"
	t.Setenv("METRONOME_SLACK_BOT_TOKEN", secret)
	issuer := oidctest.New(t)
	personToken := oidctest.Sign(t, "RS256", "first", map[string]any{
		"iss": issuer.URL, "aud": "metronome", "sub": "pat-subject", "email": "pat@example.com", "email_verified": true, "exp": time.Now().Add(time.Hour).Unix(),
	})
	child := filepath.Join(dir, "clean-child")
	command, _ := json.Marshal([]string{"sh", "-ec", `test "${METRONOME_SLACK_BOT_TOKEN-unset}" = unset; touch "$1"; printf '%s\n' '{"items":[]}'`, "sh", child})
	text := fmt.Sprintf(`{"version":1,"actor":"pat","operators":["pat"],"board_url":"https://board.example.com/nested/board/","auth":{"issuer":%q,"audience":"metronome","actor_claim":"email","actor_domain":"example.com","require_email_verified":true},"slack":{"email_domains":["example.com"],"every":"20ms"},"workstreams":[{"name":"example","intake":{"actor":"pat","every":"1h","command":%s}}]}`, issuer.URL, command)
	if err := os.WriteFile(config, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var messages []string
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+secret {
			t.Error("wrong Slack credential")
		}
		switch r.URL.Path {
		case "/api/auth.test":
			fmt.Fprint(w, `{"ok":true,"team_id":"TEXAMPLE"}`)
		case "/api/users.lookupByEmail":
			if r.URL.Query().Get("email") != "pat@example.com" {
				t.Error("unexpected Slack recipient")
			}
			fmt.Fprint(w, `{"ok":true,"user":{"id":"UPAT","team_id":"TEXAMPLE","profile":{"email":"pat@example.com"},"is_email_confirmed":true,"deleted":false,"is_bot":false,"is_restricted":false,"is_ultra_restricted":false}}`)
		case "/api/conversations.open":
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["users"] != "UPAT" {
				t.Errorf("unexpected DM recipient: %v (%v)", body, err)
			}
			fmt.Fprint(w, `{"ok":true,"channel":{"id":"DPAT"}}`)
		case "/api/chat.postMessage":
			var body struct {
				Channel     string          `json:"channel"`
				Text        string          `json:"text"`
				UnfurlLinks bool            `json:"unfurl_links"`
				UnfurlMedia bool            `json:"unfurl_media"`
				Blocks      json.RawMessage `json:"blocks"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Channel != "DPAT" || body.UnfurlLinks || body.UnfurlMedia || len(body.Blocks) != 0 {
				t.Error("invalid message body", err)
			}
			mu.Lock()
			defer mu.Unlock()
			messages = append(messages, body.Text)
			fmt.Fprintf(w, `{"ok":true,"channel":"DPAT","ts":"123.%06d"}`, len(messages))
		default:
			t.Errorf("unexpected Slack method: %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer fake.Close()
	endpoint, _ := url.Parse(fake.URL)
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mapped := r.Clone(r.Context())
		mapped.URL.Scheme, mapped.URL.Host = endpoint.Scheme, endpoint.Host
		return fake.Client().Transport.RoundTrip(mapped)
	})
	serveCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	started, done := make(chan string, 1), make(chan int, 1)
	var log runOutputBuffer
	start := func(serveCtx context.Context, cancel context.CancelFunc) (string, func()) {
		t.Helper()
		go func() {
			done <- cli.RunWithDeps(serveCtx, []string{"serve", "--config", config, "--addr", "127.0.0.1:0", "--db", db, "--tick", "1h"},
				serveOutput{&log, started}, &log, cli.Deps{SlackTransport: transport})
		}()
		stop := sync.OnceFunc(func() {
			cancel()
			if code := <-done; code != 0 {
				t.Errorf("serve exited %d: %s", code, log.String())
			}
		})
		t.Cleanup(stop)
		select {
		case address := <-started:
			probe := api.Client{BaseURL: address}
			waitFor(t, func() bool {
				var readiness struct{ Status string }
				return probe.Get(serveCtx, "/readyz", &readiness) == nil && readiness.Status == "ready"
			})
			return address, stop
		case <-serveCtx.Done():
			t.Fatal(log.String())
			return "", stop
		}
	}
	address, stop := start(serveCtx, cancel)
	defer stop()
	client := api.Client{BaseURL: address, Token: func(context.Context) (string, error) { return personToken, nil }}
	completedSlackRound := func(ctx context.Context) time.Time {
		var board api.Board
		if client.Get(ctx, "/v1/board", &board) == nil {
			for _, loop := range board.Loops {
				if loop.Name == "slack" {
					return loop.LastSuccessAt
				}
			}
		}
		return time.Time{}
	}
	var health struct {
		SlackAsks *supervise.SlackAskStatus `json:"slack_asks"`
	}
	var eventFeed json.RawMessage
	waitFor(t, func() bool {
		if client.Get(serveCtx, "/healthz", &health) != nil || client.Get(serveCtx, "/v1/events", &eventFeed) != nil {
			return false
		}
		return health.SlackAsks != nil && strings.Count(string(eventFeed), "redacted-slack-") == 7 && fileExists(child)
	})
	initialRound := completedSlackRound(serveCtx)
	waitFor(t, func() bool {
		return completedSlackRound(serveCtx).After(initialRound) && client.Get(serveCtx, "/healthz", &health) == nil
	})
	assertSkips := func() {
		t.Helper()
		skipped := health.SlackAsks.Skipped
		if len(skipped) != 2 || skipped["no_owner"] != 1 || skipped["invalid-actor"] != 1 {
			t.Fatalf("expected only flag skips, with mapping denial before opt-out: %v", skipped)
		}
	}
	assertSkips()
	if err := client.Get(serveCtx, "/v1/events", &eventFeed); err != nil || strings.Count(string(eventFeed), "redacted-slack-") != 7 {
		t.Fatalf("completed Slack round did not leave exactly the seven eligible receipts: %v", err)
	}
	mu.Lock()
	initialPosts := len(messages)
	initialText := strings.Join(messages, "\n")
	mu.Unlock()
	reviewPosts := strings.Count(initialText, "Review on GitHub")
	if initialPosts != 7 || reviewPosts != 1 {
		t.Fatalf("expected one post per eligible flag including AskReview, got %d posts and %d reviews", initialPosts, reviewPosts)
	}
	for _, ref := range []string{"ACME-3", "ACME-4"} {
		if strings.Contains(initialText, ref) {
			t.Fatalf("unexpected Slack post for %s", ref)
		}
	}
	var settingsRequests int
	settingsHTTP := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		settingsRequests++
		return http.DefaultTransport.RoundTrip(r)
	})}
	runSettings := func(args ...string) (int, string, string) {
		var out, stderr bytes.Buffer
		code := cli.RunWithDeps(serveCtx, append([]string{"--server", address}, args...), &out, &stderr, cli.Deps{HTTP: settingsHTTP, Getenv: func(name string) string {
			if name == "METRONOME_TOKEN" {
				return personToken
			}
			return ""
		}})
		return code, out.String(), stderr.String()
	}
	cliSettings := func(want string, args ...string) {
		t.Helper()
		code, out, stderr := runSettings(append([]string{"settings"}, args...)...)
		if code != 0 || !strings.Contains(out, want) {
			t.Fatalf("settings %v: exit %d, out %s, stderr %s", args, code, out, stderr)
		}
	}
	for _, test := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"settings", "slack", "digest"}, 2, "settings slack off|each"},
		{[]string{"settings", "slack", "digest", "--every"}, 2, "settings slack off|each"},
		{[]string{"settings", "slack", "digest", "--every="}, 2, "settings slack off|each"},
		{[]string{"settings", "slack", "digest", "--every", "2h"}, 2, "settings slack off|each"},
		{[]string{"settings", "slack", "digest", "--every=2h"}, 2, "settings slack off|each"},
		{[]string{"settings", "slack", "digest", "--every=4h", "--every", "4h"}, 2, "settings slack off|each"},
		{[]string{"settings", "slack", "digest", "--every=4h", "surplus"}, 2, "settings slack off|each"},
		{[]string{"settings", "slack", "off", "--every", "1h"}, 2, "settings slack off|each"},
		{[]string{"settings", "slack", "each", "--every=1h"}, 2, "settings slack off|each"},
		{[]string{"settings", "slack", "weekly"}, 2, "settings slack off|each"},
		{[]string{"--as", "sam", "settings", "show"}, 1, "does not match the signed-in actor"},
		{[]string{"--as", "sam", "settings", "slack", "off"}, 1, "does not match the signed-in actor"},
		{[]string{"--as", "sam", "settings", "slack", "digest", "--every", "1h"}, 1, "does not match the signed-in actor"},
	} {
		before := settingsRequests
		if code, out, stderr := runSettings(test.args...); code != test.code || out != "" || !strings.Contains(stderr, test.want) {
			t.Fatalf("settings %v: exit %d, out %q, stderr %q", test.args, code, out, stderr)
		}
		if test.code == 2 && settingsRequests != before {
			t.Fatalf("settings %v made an HTTP request despite invalid arguments", test.args)
		}
	}
	cliSettings("each", "show")
	cliSettings("settings slack off|each", "--help")
	for _, every := range []string{"1h", "4h", "24h"} {
		cliSettings("digest (every "+every+")", "slack", "digest", "--every", every)
		cliSettings("digest (every "+every+")", "show")
	}
	cliSettings("digest (every 4h)", "slack", "digest", "--every=4h")
	cliSettings("digest (every 4h)", "show")
	cliSettings("off", "slack", "off")
	cliSettings("off", "show")
	skipOff := func(want int) bool {
		health.SlackAsks = nil
		return client.Get(serveCtx, "/healthz", &health) == nil && health.SlackAsks != nil && health.SlackAsks.Skipped["off"] == want
	}
	if !skipOff(0) {
		t.Fatalf("delivered asks appeared as opt-out skips: %+v", health.SlackAsks)
	}
	const newQuestion = "Ask raised while delivery is off"
	var raised flow.Result
	if err := client.Post(serveCtx, "/v1/flags", "", api.FlagRequest{Subject: item, Ask: flow.AskAnswer, Question: newQuestion}, &raised); err != nil {
		t.Fatal(err)
	}
	var previous, observedOffRound time.Time
	waitFor(t, func() bool {
		previous = completedSlackRound(serveCtx)
		return !previous.IsZero()
	})
	waitFor(t, func() bool {
		observedOffRound = completedSlackRound(serveCtx)
		return observedOffRound.After(previous) && skipOff(1)
	})
	waitFor(t, func() bool { return completedSlackRound(serveCtx).After(observedOffRound) })
	mu.Lock()
	postsWhileOff := len(messages)
	mu.Unlock()
	if postsWhileOff != 7 {
		t.Fatalf("expected no new post while off, got %d total posts", postsWhileOff)
	}
	sqlite, err := sql.Open("sqlite", db)
	if err != nil {
		t.Fatal(err)
	}
	defer sqlite.Close()
	sqlite.SetMaxOpenConns(1)
	exec := func(statement string) {
		t.Helper()
		if _, err := sqlite.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	exec(`PRAGMA busy_timeout=5000`)
	var receiptCount int
	if err := sqlite.QueryRowContext(serveCtx, `SELECT count(*) FROM events WHERE type IN ('slack_ask_message', 'slack_digest_sent')`).Scan(&receiptCount); err != nil || receiptCount != 7 {
		t.Fatalf("off or generic review wait produced a receipt: count=%d, err=%v", receiptCount, err)
	}
	cliSettings("digest (every 1h)", "slack", "digest", "--every", "1h")
	previous = completedSlackRound(serveCtx)
	waitFor(t, func() bool { return completedSlackRound(serveCtx).After(previous) && skipOff(0) })
	assertSkips()
	mu.Lock()
	postsBeforeDue := len(messages)
	mu.Unlock()
	if err := sqlite.QueryRowContext(serveCtx, `SELECT count(*) FROM events WHERE type IN ('slack_ask_message', 'slack_digest_sent')`).Scan(&receiptCount); err != nil || receiptCount != 7 || postsBeforeDue != 7 {
		t.Fatalf("before digest due time: posts=%d, receipts=%d, err=%v", postsBeforeDue, receiptCount, err)
	}
	exec(`CREATE TRIGGER reject_ask_receipt BEFORE INSERT ON events WHEN NEW.type = 'slack_ask_message'
		BEGIN SELECT RAISE(ABORT, 'test receipt rejection'); END`)
	cliSettings("each", "slack", "each")
	waitFor(t, func() bool { return skipOff(0) && health.SlackAsks.Pending == 1 })
	previous = completedSlackRound(serveCtx)
	waitFor(t, func() bool { return completedSlackRound(serveCtx).After(previous) })
	if err := sqlite.QueryRowContext(serveCtx, `SELECT count(*) FROM events WHERE type = 'slack_ask_message'`).Scan(&receiptCount); err != nil || receiptCount != 7 {
		t.Fatalf("blocked receipt reached SQLite: count=%d, err=%v", receiptCount, err)
	}
	exec(`DROP TRIGGER reject_ask_receipt`)
	waitFor(t, func() bool {
		return skipOff(0) && health.SlackAsks.Pending == 0 && client.Get(serveCtx, "/v1/events", &eventFeed) == nil && strings.Count(string(eventFeed), "redacted-slack-") == 8
	})
	stop()
	if len(messages) != 8 || strings.Count(strings.Join(messages, "\n"), newQuestion) != 1 {
		t.Fatalf("expected one post per flag, not per generic review wait: %v", messages)
	}
	for _, expect := range []struct{ header, hint, item, question string }{
		{"slice I1.1, decide", "metronome answer", "I1", preview},
		{"slice I1.1, answer", "metronome answer", "I1", preview},
		{"item-level, approve", "metronome plan approve I1", "I1", preview},
		{"slice I1.1, verify", "metronome answer", "I1", preview},
		{"slice I1.1, merge", "Merge in GitHub", "I1", "GitHub pending"},
		{"slice I1.1, review", "Review on GitHub", "I1", "Review acme/app#1 on GitHub: https://github.com/acme/app/pull/1"},
		{"item-level, verify", `"Signed off"`, "I2", ""},
		{"item-level, answer", "metronome answer", "I1", newQuestion},
	} {
		var matches int
		for _, message := range messages {
			lines := strings.Split(message, "\n")
			if len(lines) != 3 || !strings.Contains(lines[0], "("+expect.header+" ask ") {
				continue
			}
			matches++
			title := "ACME-1 — Export &lt;files&gt;"
			if expect.item == "I2" {
				title = "ACME-2 — Deploy"
			}
			if !strings.Contains(lines[0], title) || !strings.Contains(lines[2], expect.hint) ||
				!strings.Contains(lines[2], "<https://board.example.com/nested/board/items/"+expect.item+"|Open on the board>") {
				t.Errorf("missing context for %s: %q", expect.header, message)
			}
			question := strings.NewReplacer("&lt;", "<", "&gt;", ">").Replace(lines[1])
			if expect.question == preview {
				if !utf8.ValidString(question) || utf8.RuneCountInString(question) != 240 || !strings.HasSuffix(question, "…") ||
					!strings.HasPrefix(preview, strings.TrimSuffix(question, "…")) || !strings.Contains(lines[1], "&lt;!here&gt;") {
					t.Errorf("invalid question preview for %s: %q", expect.header, lines[1])
				}
			} else if question == "" || (expect.question != "" && question != expect.question) {
				t.Errorf("wrong question for %s: %q", expect.header, question)
			}
		}
		if matches != 1 {
			t.Errorf("expected one message for %s, got %d", expect.header, matches)
		}
	}
	if strings.Contains(strings.Join(messages, "\n"), "end-sentinel") {
		t.Fatal("question was not truncated")
	}
	assertSkips()
	st, err = store.OpenSQLite(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	events, err := st.Load(ctx)
	closeErr := st.Close()
	if err != nil {
		t.Fatal(err)
	}
	if closeErr != nil {
		t.Fatal(closeErr)
	}
	var public []flow.Event
	if err := json.Unmarshal(eventFeed, &public); err != nil {
		t.Fatal(err)
	}
	var expected flow.SlackAskMessage
	for _, event := range raised.Events {
		if event.Type == flow.EvFlagRaised {
			if err := json.Unmarshal(event.Data, &expected); err != nil {
				t.Fatal(err)
			}
			expected.SlackAskSpan.Person = "pat"
			expected.OwnedSeq = event.Seq
			expected.Op = flow.SlackAskPost
			expected.SlackAskCoordinates = flow.SlackAskCoordinates{Team: "TEXAMPLE", Channel: "DPAT", TS: "123.000008"}
		}
	}
	var recovered flow.Event
	askFlagIDs := make(map[string]bool)
	for _, event := range events {
		if event.Type != flow.EvFlagRaised {
			continue
		}
		var flag struct {
			ID      string       `json:"flag_id"`
			Subject flow.Subject `json:"subject"`
		}
		if err := json.Unmarshal(event.Data, &flag); err != nil {
			t.Fatal(err)
		}
		if flag.Subject.Kind == flow.SubjectSlice && flag.Subject.ID == reviewOnly {
			t.Fatal("generic review wait fixture unexpectedly has an ask flag")
		}
		askFlagIDs[flag.ID] = true
	}
	for _, event := range events {
		if event.Type == flow.EvSlackAskMessage {
			var receipt flow.SlackAskMessage
			if err := json.Unmarshal(event.Data, &receipt); err != nil || !askFlagIDs[receipt.FlagID] {
				t.Fatalf("Slack ask receipt without a corresponding flag: %s (%v)", event.Data, err)
			}
		}
		if event.ID == expected.RequestID()+"/0" {
			recovered = event
		}
	}
	var receipt flow.SlackAskMessage
	ref, title := "ACME-1", "Export <files>"
	expected.PostedRef, expected.PostedTitle = &ref, &title
	if recovered.Type != flow.EvSlackAskMessage || json.Unmarshal(recovered.Data, &receipt) != nil || !reflect.DeepEqual(receipt, expected) || strings.Contains(string(recovered.Data), newQuestion) {
		t.Fatal("recovery did not persist the original Slack receipt with its deterministic event ID")
	}
	var stub flow.Event
	for _, event := range public {
		if event.Seq == recovered.Seq {
			stub = event
			break
		}
	}
	if stub.ID != fmt.Sprintf("redacted-slack-%d", recovered.Seq) || stub.Type != flow.EvSlackAskMessage || string(stub.Data) != `{"redacted":true}` {
		t.Fatal("public receipt stub did not preserve sequence and type while redacting the payload")
	}
	persisted, _ := json.Marshal(events)
	healthJSON, _ := json.Marshal(health)
	if strings.Contains(string(persisted)+string(healthJSON)+log.String()+string(eventFeed), secret) ||
		strings.Contains(string(eventFeed), "DPAT") || strings.Contains(string(eventFeed), "slack-ask:") {
		t.Fatal("exposed a Slack credential or receipt coordinate")
	}
	t.Setenv("METRONOME_SLACK_BOT_TOKEN", secret)
	restartCtx, cancelRestart := context.WithTimeout(ctx, 10*time.Second)
	address, stopRestart := start(restartCtx, cancelRestart)
	defer stopRestart()
	client.BaseURL = address
	waitFor(t, func() bool {
		previous = completedSlackRound(restartCtx)
		return !previous.IsZero()
	})
	waitFor(t, func() bool { return completedSlackRound(restartCtx).After(previous) })
	stopRestart()
	if len(messages) != 8 {
		t.Fatalf("restart reposted committed asks: %d total posts, want 8", len(messages))
	}
	st, err = store.OpenSQLite(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	oldClock := func() time.Time { return time.Now().Add(-2 * time.Hour) }
	digestEng, err := flow.NewEngine(ctx, flow.DefaultConfig(), st, oldClock)
	if err != nil {
		st.Close()
		t.Fatal(err)
	}
	digestCtx := flow.WithAuth(ctx, issuer.URL, "pat-subject")
	setting, err := digestEng.SetSlackPreference(digestCtx, "pat", "", flow.SlackPreference{Mode: "digest", Every: "1h"})
	closeErr = st.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("seed due digest setting: %v, close: %v", err, closeErr)
	}
	digestKey := flow.SlackDigestKey{Person: "pat", BasisSeq: setting.Events[0].Seq}
	exec(`CREATE TRIGGER reject_digest_receipt BEFORE INSERT ON events WHEN NEW.type = 'slack_digest_sent'
		BEGIN SELECT RAISE(ABORT, 'test digest receipt rejection'); END`)
	t.Setenv("METRONOME_SLACK_BOT_TOKEN", secret)
	serveDigestCtx, cancelDigest := context.WithTimeout(ctx, 10*time.Second)
	address, stopDigest := start(serveDigestCtx, cancelDigest)
	defer stopDigest()
	client.BaseURL = address
	digestPending := func(want int) bool {
		health.SlackAsks = nil
		return client.Get(serveDigestCtx, "/healthz", &health) == nil && health.SlackAsks != nil && health.SlackAsks.Pending == want
	}
	waitFor(t, func() bool { return digestPending(1) })
	previous = completedSlackRound(serveDigestCtx)
	waitFor(t, func() bool { return completedSlackRound(serveDigestCtx).After(previous) && digestPending(1) })
	if err := sqlite.QueryRowContext(ctx, `SELECT count(*) FROM events WHERE type = 'slack_digest_sent'`).Scan(&receiptCount); err != nil || receiptCount != 0 {
		t.Fatalf("blocked digest receipt reached SQLite: count=%d, err=%v", receiptCount, err)
	}
	if err := client.Post(serveDigestCtx, "/v1/me/settings/notify-slack", "", flow.SlackPreference{Mode: "digest", Every: "4h"}, nil); err != nil {
		t.Fatal(err)
	}
	exec(`DROP TRIGGER reject_digest_receipt`)
	var digestStub flow.Event
	waitFor(t, func() bool {
		if !digestPending(0) || client.Get(serveDigestCtx, "/v1/events", &public) != nil {
			return false
		}
		for _, event := range public {
			if event.Type == flow.EvSlackDigestSent {
				digestStub = event
				return true
			}
		}
		return false
	})
	previous = completedSlackRound(serveDigestCtx)
	waitFor(t, func() bool { return completedSlackRound(serveDigestCtx).After(previous) })
	stopDigest()
	if len(messages) != 9 || !strings.Contains(messages[8], newQuestion) || strings.Contains(messages[8], "ACME-4") ||
		!strings.HasSuffix(messages[8], "<https://board.example.com/nested/board/|Open on the board>") {
		t.Fatalf("expected one digest with open asks but no generic review wait: %v", messages)
	}
	if digestStub.ID != fmt.Sprintf("redacted-slack-%d", digestStub.Seq) || string(digestStub.Data) != `{"redacted":true}` {
		t.Fatalf("digest receipt not redacted: %+v", digestStub)
	}
	var digestID string
	var digestData []byte
	if err := sqlite.QueryRowContext(ctx, `SELECT id, data FROM events WHERE seq = ?`, digestStub.Seq).Scan(&digestID, &digestData); err != nil {
		t.Fatal(err)
	}
	var digestReceipt flow.SlackDigestSent
	if err := json.Unmarshal(digestData, &digestReceipt); err != nil || digestID != digestKey.RequestID()+"/0" ||
		digestReceipt.SlackDigestKey != digestKey || digestReceipt.Channel != "DPAT" || digestReceipt.TS != "123.000009" ||
		digestReceipt.Listed != 8 || digestReceipt.More != 0 {
		t.Fatalf("unexpected durable digest receipt: %s %s (%v)", digestID, digestData, err)
	}
	if err := sqlite.QueryRowContext(ctx, `SELECT count(*) FROM events WHERE type = 'slack_digest_sent'`).Scan(&receiptCount); err != nil || receiptCount != 1 {
		t.Fatalf("expected exactly one durable digest receipt: count=%d, err=%v", receiptCount, err)
	}
}

func TestServeConfigSlackAskStartupGates(t *testing.T) {
	const slackBlock = `,"board_url":"https://board.example.com","slack":{"email_domains":["example.com"],"every":"20ms"}`
	for _, test := range []struct{ name, block string }{{"unconfigured", ""}, {"auth off", slackBlock}} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			config, db := filepath.Join(dir, "instance.json"), filepath.Join(dir, "events.db")
			if err := os.WriteFile(config, []byte(`{"version":1,"actor":"pat"`+test.block+`}`), 0o600); err != nil {
				t.Fatal(err)
			}
			st, err := store.OpenSQLite(t.Context(), db)
			if err != nil {
				t.Fatal(err)
			}
			eng, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), st, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := eng.SyncBacklog(t.Context(), "pat", "", "", []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat"}}); err != nil {
				t.Fatal(err)
			}
			if _, err := eng.RaiseFlag(t.Context(), "pat", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Deliverable ask", ""); err != nil {
				t.Fatal(err)
			}
			if err := st.Close(); err != nil {
				t.Fatal(err)
			}
			t.Setenv("METRONOME_SLACK_BOT_TOKEN", "test-secret")
			transport := roundTripFunc(func(*http.Request) (*http.Response, error) {
				t.Error("Slack request from unconfigured service")
				return nil, fmt.Errorf("unexpected Slack request")
			})
			args := []string{"serve", "--config", config, "--addr", "127.0.0.1:0", "--db", db}
			if test.block != "" {
				var out bytes.Buffer
				if code := cli.RunWithDeps(t.Context(), args, &out, &out, cli.Deps{SlackTransport: transport}); code == 0 ||
					!strings.Contains(out.String(), "slack requires auth") || strings.Contains(out.String(), "test-secret") {
					t.Fatalf("invalid Slack configuration: exit %d, %s", code, out.String())
				}
				return
			}
			ctx, cancel := context.WithCancel(t.Context())
			started, done := make(chan string, 1), make(chan int, 1)
			var out runOutputBuffer
			go func() {
				done <- cli.RunWithDeps(ctx, args, serveOutput{&out, started}, &out, cli.Deps{SlackTransport: transport})
			}()
			defer func() {
				cancel()
				if code := <-done; code != 0 {
					t.Errorf("serve exited %d: %s", code, out.String())
				}
			}()
			select {
			case address := <-started:
				client := api.Client{BaseURL: address}
				var board api.Board
				waitFor(t, func() bool { return client.Get(ctx, "/v1/board", &board) == nil })
				for _, loop := range board.Loops {
					if loop.Kind == "slack" {
						t.Fatalf("started Slack loop without configuration: %+v", loop)
					}
				}
			case <-time.After(5 * time.Second):
				t.Fatal("serve did not start", out.String())
			}
		})
	}
}
