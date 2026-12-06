package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/oidc/oidctest"
	"github.com/jystringfellow/metronome/internal/secretenv"
	"github.com/jystringfellow/metronome/internal/store"
	"github.com/jystringfellow/metronome/internal/supervise"
)

type serveOutput struct {
	io.Writer
	started chan string
}

func (out serveOutput) Write(data []byte) (int, error) {
	if strings.HasPrefix(string(data), "metronome serving on ") {
		out.started <- strings.Fields(string(data))[3]
	}
	return out.Writer.Write(data)
}

func newReleaseServiceEnv(t *testing.T) *env {
	t.Helper()
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	started := make(chan string, 1)
	done := make(chan int, 1)
	config := filepath.Join(dir, "config.json")
	if err := os.WriteFile(config, []byte(`{"version":1,"actor":"metronome","operators":["operator"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var log runOutputBuffer
	go func() {
		done <- cli.Run(ctx, []string{"serve", "--addr", "127.0.0.1:0", "--db", filepath.Join(dir, "metronome.db"), "--config", config}, serveOutput{&log, started}, &log)
	}()
	t.Cleanup(func() {
		cancel()
		if code := <-done; code != 0 {
			t.Errorf("serve exited %d: %s", code, log.String())
		}
	})
	probeCtx, stopProbe := context.WithTimeout(ctx, 5*time.Second)
	defer stopProbe()
	var address string
	select {
	case address = <-started:
	case <-probeCtx.Done():
		t.Fatal("serve did not start:", log.String())
	}
	client := api.Client{BaseURL: address}
	for {
		var readiness struct{ Status string }
		err := client.Get(probeCtx, "/readyz", &readiness)
		if err == nil && readiness.Status == "ready" {
			return &env{t: t, dir: dir, url: address}
		}
		select {
		case <-probeCtx.Done():
			t.Fatalf("serve did not become ready: %+v, %v\n%s", readiness, err, log.String())
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestReleaseServiceEnvIsReady(t *testing.T) {
	t.Parallel()
	e := newReleaseServiceEnv(t)
	client := api.Client{BaseURL: e.url}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var readiness struct{ Status string }
	if err := client.Get(ctx, "/readyz", &readiness); err != nil || readiness.Status != "ready" {
		t.Fatalf("release fixture returned before service was ready: %+v, %v", readiness, err)
	}
}

func startConfiguredReleaseService(t *testing.T, db, config string) (api.Client, func()) {
	t.Helper()
	client, _, stop := startConfiguredService(t, db, config)
	return client, stop
}

func startConfiguredService(t *testing.T, db, config string) (api.Client, *runOutputBuffer, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	started, done := make(chan string, 1), make(chan int, 1)
	var log runOutputBuffer
	go func() {
		done <- cli.Run(ctx, []string{"serve", "--config", config, "--addr", "127.0.0.1:0", "--db", db, "--tick", "1h"},
			serveOutput{&log, started}, &log)
	}()
	stop := sync.OnceFunc(func() {
		cancel()
		if code := <-done; code != 0 {
			t.Errorf("serve exited %d: %s", code, log.String())
		}
	})
	t.Cleanup(stop)
	probe, stopProbe := context.WithTimeout(ctx, 5*time.Second)
	defer stopProbe()
	var client api.Client
	select {
	case address := <-started:
		client = api.Client{BaseURL: address, Actor: "owner"}
	case code := <-done:
		done <- code
		t.Fatalf("serve exited before listening: %s", log.String())
	case <-probe.Done():
		t.Fatalf("serve did not start: %s", log.String())
	}
	waitFor(t, func() bool {
		var readiness struct{ Status string }
		return client.Get(probe, "/readyz", &readiness) == nil && readiness.Status == "ready"
	})
	return client, &log, stop
}

func writeServeConfig(t *testing.T, path, config string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
}

func workstreamViews(t *testing.T, client api.Client) []flow.WorkstreamView {
	t.Helper()
	var views []flow.WorkstreamView
	if err := client.Get(t.Context(), "/v1/workstreams", &views); err != nil {
		t.Fatal(err)
	}
	return views
}

func workstreamList(t *testing.T, client api.Client, flags ...string) string {
	t.Helper()
	var out, errOut bytes.Buffer
	args := append([]string{"--server", client.BaseURL, "--as", client.Actor, "workstream", "list"}, flags...)
	if code := cli.Run(t.Context(), args, &out, &errOut); code != 0 {
		t.Fatalf("workstream list exited %d: %s", code, errOut.String())
	}
	return out.String()
}

func createRuntimeWorkstream(t *testing.T, client api.Client) {
	t.Helper()
	if err := client.Post(t.Context(), "/v1/workstreams", "", api.WorkstreamCreateRequest{Name: "runtime"}, nil); err != nil {
		t.Fatal(err)
	}
}

func TestServeInvalidWorkstreamDefaults(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ config, diagnostic string }{
		{`"workstream_defaults":{"merge":{"on_conflict":"bad"}}`, "workstream_defaults:"},
		{`"workstream_defaults":{"review":{"trust":[]}}`, "workstream_defaults:"},
		{`"workstream_defaults":{"plan_gate":{"approval":"human_from_tier","human_from_tier":4}}`, "workstream_defaults:"},
		{`"workstreams":[{"name":"team","plan_gate":{"approval":"human_from_tier","human_from_tier":4}}]`, "workstream team:"},
	} {
		dir := t.TempDir()
		config, db := filepath.Join(dir, "config.json"), filepath.Join(dir, "tracker.db")
		writeServeConfig(t, config, `{"version":1,`+test.config+`}`)
		var out, errOut bytes.Buffer
		if code := cli.Run(t.Context(), []string{"serve", "--config", config, "--db", db, "--addr", "127.0.0.1:0"}, &out, &errOut); code != 2 ||
			!strings.Contains(errOut.String(), test.diagnostic) {
			t.Fatal(code, errOut.String())
		}
		if _, err := os.Stat(db); !os.IsNotExist(err) || out.Len() != 0 {
			t.Fatalf("invalid config must not open the database or serve: %v, %q", err, out.String())
		}
	}
}

func TestServeWorkstreamDefaultsTrustedBots(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	config, db := filepath.Join(dir, "config.json"), filepath.Join(dir, "tracker.db")
	writeServeConfig(t, config, `{"version":1,"actor":"owner","workstream_defaults":{"review":{"trusted_bots":["Example-Bot[bot]"]}},
		"workstreams":[{"name":"team"},{"name":"acme","review":{"trusted_bots":["other-bot"]}},
		{"name":"example","review":{"trusted_bots":[]}}]}`)
	client, stop := startConfiguredReleaseService(t, db, config)
	defer stop()
	createRuntimeWorkstream(t, client)
	var board api.Board
	if err := client.Get(t.Context(), "/v1/board", &board); err != nil {
		t.Fatal(err)
	}
	var listed []flow.WorkstreamView
	if err := json.Unmarshal([]byte(workstreamList(t, client, "--json")), &listed); err != nil {
		t.Fatal(err)
	}
	text := workstreamList(t, client)
	for _, view := range []struct {
		name    string
		streams []flow.WorkstreamView
	}{{"workstreams", workstreamViews(t, client)}, {"board", board.Workstreams}, {"list", listed}} {
		if len(view.streams) != 5 {
			t.Fatalf("%s: %+v", view.name, view.streams)
		}
		for _, ws := range view.streams {
			wantBots, wantSource := []string{"example-bot"}, flow.SettingSourceDefaults
			switch ws.Name {
			case "acme":
				wantBots, wantSource = []string{"other-bot"}, flow.SettingSourceWorkstream
			case "example":
				wantBots, wantSource = []string{}, flow.SettingSourceWorkstream
			case "default", "runtime", "team":
			default:
				t.Fatalf("%s: unexpected workstream %s", view.name, ws.Name)
			}
			if !reflect.DeepEqual(ws.Review.TrustedBots, wantBots) || ws.Sources["review.trusted_bots"] != wantSource {
				t.Fatalf("%s: %s bots = %v, source = %s", view.name, ws.Name, ws.Review.TrustedBots, ws.Sources["review.trusted_bots"])
			}
		}
	}
	for _, name := range []string{"default", "runtime", "team"} {
		if !slices.Contains(strings.Split(text, "\n"), name+" from defaults: review.trusted_bots") {
			t.Fatal(text)
		}
	}
	if strings.Contains(text, "acme from defaults:") || strings.Contains(text, "example from defaults:") {
		t.Fatal(text)
	}
}

func TestServeRestartWithChangedDefaultsWritesNoEvents(t *testing.T) {
	dir := t.TempDir()
	config, db := filepath.Join(dir, "config.json"), filepath.Join(dir, "tracker.db")
	const declared = `"version":1,"actor":"owner","workstreams":[{"name":"team","review":{"changes_requested":true,"hold_ask_after":"0"},
		"merge":{"on_conflict":"rework","land_older_first":false,"hold_timeout":"90m"},"limits":{"execute":5},"plan_gate":{"approval":"human_from_tier","human_from_tier":2}}]`
	writeServeConfig(t, config, `{`+declared+`}`)
	client, stop := startConfiguredReleaseService(t, db, config)
	createRuntimeWorkstream(t, client)
	stop()
	client, stop = startConfiguredReleaseService(t, db, config)
	before := workstreamViews(t, client)
	stop()

	writeServeConfig(t, config, `{`+declared+`,"workstream_defaults":{
		"review":{"ready_requires":"complete_activity","changes_requested":false,"fix_command":"/example fix","quiet_period":"1m","hold_ask_after":"30m","trust":["acme"],
			"trusted_bots":["example-bot"],"required_ai_reviewers":["acme-bot"],"fallback_approvers":["team"],
			"reply_footer":"Example reply.","pr_footer":"Example PR."},
		"merge":{"on_conflict":"ignore","on_behind":"ignore","on_red_after_approval":"rework","update_behind":"always","land_older_first":true,"hold_timeout":"300m"},
		"release":{"claim_tiers":"none"},"plan_gate":{"approval":"never"},
		"limits":{"ready":11,"plan":4,"execute":6,"review":9,"release":3}}}`)
	var called bool
	var firstSeq, lastSeq int64
	restore := cli.SetInstanceAppliedHook(func(engineStart, applied int64) {
		called, firstSeq, lastSeq = true, engineStart, applied
	})
	defer restore()
	client, stop = startConfiguredReleaseService(t, db, config)
	after := workstreamViews(t, client)
	text := workstreamList(t, client)
	stop()
	if !called || firstSeq == 0 || firstSeq != lastSeq {
		t.Fatalf("instance apply hook called=%v, event sequence %d → %d", called, firstSeq, lastSeq)
	}
	if len(before) != 3 || len(after) != 3 {
		t.Fatal(before, after)
	}
	for index, ws := range after {
		want := before[index]
		want.Review = flow.ReviewSettings{ReadyRequires: flow.ReadyRequiresCompleteActivity, Command: "/example fix", QuietSeconds: 60, HoldAskAfterSeconds: 1800, Trust: "logins", Logins: []string{"acme"},
			TrustedBots: []string{"example-bot"}, RequiredAIReviewers: []string{"acme-bot"}, FallbackApprovers: []string{"team"},
			ReplyFooter: "Example reply.", PRFooter: "Example PR."}
		beforeTimeout := "4h0m0s"
		if want.Name == "team" {
			beforeTimeout = "1h30m0s"
		}
		if want.Merge.LandOlderFirst || want.Merge.HoldTimeout != beforeTimeout {
			t.Fatal(want)
		}
		want.Merge = flow.DefaultMergeSettings()
		want.Merge.OnConflict, want.Merge.OnBehind, want.Merge.OnRedAfterApproval, want.Merge.UpdateBehind = "ignore", "ignore", "rework", "always"
		want.Merge.LandOlderFirst, want.Merge.HoldTimeout = true, "5h0m0s"
		want.Release = flow.ReleaseSettings{ClaimTiers: "none"}
		want.PlanGate = flow.PlanGate{Approval: "never"}
		want.Limits = flow.StageLimits{Ready: 11, Plan: 4, Execute: 6, Review: 9, Release: 3}
		want.Sources = maps.Clone(want.Sources)
		if want.Name == "team" {
			want.Review.ChangesRequested = true
			want.Review.HoldAskAfterSeconds = 0
			want.Merge.OnConflict = "rework"
			want.Merge.LandOlderFirst, want.Merge.HoldTimeout = false, "1h30m0s"
			want.PlanGate = flow.PlanGate{Approval: "human_from_tier", HumanFromTier: 2}
			want.Limits.Execute = 5
		}
		var inherited []string
		for field := range want.Sources {
			if slices.Contains([]string{"merge.auto_tiers", "merge.approvers", "merge.auto_merge_delay"}, field) {
				want.Sources[field] = flow.SettingSourceBuiltIn
				continue
			}
			if want.Name == "team" && slices.Contains([]string{"review.changes_requested", "review.hold_ask_after", "merge.on_conflict", "merge.land_older_first", "merge.hold_timeout", "plan_gate.approval", "limits.execute"}, field) {
				want.Sources[field] = flow.SettingSourceWorkstream
			} else {
				want.Sources[field] = flow.SettingSourceDefaults
				inherited = append(inherited, field)
			}
		}
		if !reflect.DeepEqual(ws, want) {
			t.Fatalf("%s after restart:\n got %+v\nwant %+v", ws.Name, ws, want)
		}
		slices.Sort(inherited)
		if !slices.Contains(strings.Split(text, "\n"), ws.Name+" from defaults: "+strings.Join(inherited, ", ")) {
			t.Fatal(text)
		}
	}
}

func TestServeEmptyDefaultsMatchesNone(t *testing.T) {
	t.Parallel()
	start := func(defaults string) (string, []flow.WorkstreamView) {
		dir := t.TempDir()
		config, db := filepath.Join(dir, "config.json"), filepath.Join(dir, "tracker.db")
		writeServeConfig(t, config, `{"version":1,"actor":"owner","workstreams":[{"name":"team","limits":{"execute":2}}]`+defaults+`}`)
		client, stop := startConfiguredReleaseService(t, db, config)
		defer stop()
		createRuntimeWorkstream(t, client)
		return workstreamList(t, client), workstreamViews(t, client)
	}
	withoutText, withoutViews := start("")
	emptyText, emptyViews := start(`,"workstream_defaults":{}`)
	if withoutText != emptyText || !reflect.DeepEqual(withoutViews, emptyViews) {
		t.Fatalf("empty defaults differ from absent defaults:\n%s%+v\n%s%+v", emptyText, emptyViews, withoutText, withoutViews)
	}
}

func TestServeConfigPlanGate(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	config, db := filepath.Join(dir, "config.json"), filepath.Join(dir, "tracker.db")
	writeServeConfig(t, config, `{"version":1,"actor":"owner","workstreams":[{"name":"team", "plan_gate":{"approval":"human_from_tier","human_from_tier":2}}]}`)
	assertGate := func(client api.Client) {
		t.Helper()
		views := workstreamViews(t, client)
		if len(views) != 2 || views[1].Name != "team" || views[1].Sources["plan_gate.approval"] != flow.SettingSourceWorkstream ||
			views[1].PlanGate != (flow.PlanGate{Approval: "human_from_tier", HumanFromTier: 2}) {
			t.Fatal(views)
		}
	}
	eventCount := func(client api.Client) int {
		t.Helper()
		var events []flow.Event
		if err := client.Get(t.Context(), "/v1/events", &events); err != nil {
			t.Fatal(err)
		}
		return len(events)
	}
	client, log, stop := startConfiguredService(t, db, config)
	assertGate(client)
	before := eventCount(client)
	stop()
	if !strings.Contains(log.String(), "config: workstream team plan gate set\n") {
		t.Fatal(log.String())
	}
	client, log, stop = startConfiguredService(t, db, config)
	if after := eventCount(client); after != before || !strings.Contains(log.String(), "config: workstream team unchanged\n") {
		t.Fatal(before, after, log.String())
	}
	var inherited flow.Result
	if err := client.Post(t.Context(), "/v1/workstreams/team/inherit", "", map[string][]string{"fields": {"plan_gate.approval"}}, &inherited); err != nil || len(inherited.Events) != 1 {
		t.Fatal(inherited, err)
	}
	stop()
	client, log, stop = startConfiguredService(t, db, config)
	defer stop()
	assertGate(client)
	if !strings.Contains(log.String(), "config: workstream team plan gate set\n") {
		t.Fatal(log.String())
	}
}

func TestStartupReleasePolicyNoneIsIdempotent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	config, db := filepath.Join(dir, "config.json"), filepath.Join(dir, "tracker.db")
	if err := os.WriteFile(config, []byte(`{"version":1,"actor":"example-bot","operators":["operator"],
		"workstreams":[{"name":"default","owners":["owner"],"release":{"claim_tiers":"none"}}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	client, stop := startConfiguredReleaseService(t, db, config)
	var streams []flow.WorkstreamView
	if err := client.Get(t.Context(), "/v1/workstreams", &streams); err != nil || len(streams) != 1 || streams[0].Release.ClaimTiers != "none" {
		t.Fatal(streams, err)
	}
	stop()
	client, stop = startConfiguredReleaseService(t, db, config)
	defer stop()
	var events []flow.Event
	if err := client.Get(t.Context(), "/v1/events", &events); err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, event := range events {
		if event.Type == flow.EvWorkstreamReleaseSet {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("got %d release policy events, want 1", count)
	}
}

func TestServeHoldsQueuedReleaseUntilStartupCompletes(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name      string
		collision bool
	}{
		{name: "clean startup"},
		{name: "recovery after failed apply", collision: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			config, db := filepath.Join(dir, "config.json"), filepath.Join(dir, "tracker.db")
			const instance = `"version":1,"actor":"operator","operators":["operator"]`
			writeServeConfig(t, config, `{`+instance+`,"workstreams":[
				{"name":"default","limits":{"release":0}}, {"name":"blocker","adopt_label":"reserved"}]}`)
			client, stop := startConfiguredReleaseService(t, db, config)
			fixture := &env{t: t, dir: dir, url: client.BaseURL}
			seedRelease(fixture)
			claim := func(want int, message string) {
				t.Helper()
				out, code := fixture.run("releaser", "next", "--stage", "release", "--runner", "releaser", "--item", "I1")
				if code != want || !strings.Contains(out, message) {
					t.Fatalf("release claim exited %d, want %d and %q: %s", code, want, message, out)
				}
			}
			assertWaiting := func() {
				t.Helper()
				board := fixture.board()
				if len(board.Items) != 1 || board.Items[0].ID != "I1" || board.Items[0].Status != flow.ItemAwaitingRelease || board.Items[0].HoldsRelease {
					t.Fatalf("expected I1 waiting without a slot: %+v", board.Items)
				}
			}
			assertWaiting()
			claim(1, "does not hold a release slot")
			var seed []flow.Event
			if err := client.Get(t.Context(), "/v1/events", &seed); err != nil || len(seed) == 0 {
				t.Fatal(seed, err)
			}
			stop()
			cursor := seed[len(seed)-1].Seq
			limit := `,"limits":{"release":1}`
			if test.collision {
				writeServeConfig(t, config, `{`+instance+`,"workstreams":[{"name":"default","limits":{"release":1},"adopt_label":"reserved"}]}`)
				var out, errOut bytes.Buffer
				args := []string{"serve", "--config", config, "--db", db, "--addr", "127.0.0.1:0", "--tick", "1h"}
				if code := cli.Run(t.Context(), args, &out, &errOut); code != 1 || !strings.Contains(errOut.String(), `adoption label "reserved" already used by blocker`) {
					t.Fatal(code, out.String(), errOut.String())
				}
				limit = ""
			}
			writeServeConfig(t, config, `{`+instance+`,"workstreams":[{"name":"default","merge":{"on_behind":"ignore"}`+limit+`}]}`)
			client, stop = startConfiguredReleaseService(t, db, config)
			defer stop()
			fixture.url = client.BaseURL
			views := workstreamViews(t, client)
			if len(views) != 2 || views[1].Name != "default" || views[1].Limits.Release != 1 || views[1].Merge.OnBehind != "ignore" {
				t.Fatal(views)
			}
			assertWaiting()
			assertEvents := func(want ...string) {
				t.Helper()
				var events []flow.Event
				if err := client.Get(t.Context(), fmt.Sprintf("/v1/events?after=%d", cursor), &events); err != nil {
					t.Fatal(err)
				}
				var types []string
				for _, event := range events {
					types = append(types, event.Type)
				}
				if !slices.Equal(types, want) {
					t.Fatalf("events after seed = %v, want %v", types, want)
				}
			}
			assertEvents(flow.EvWorkstreamLimitsSet, flow.EvWorkstreamMergeSet)
			claim(0, "claimed item I1 for release")
			assertEvents(flow.EvWorkstreamLimitsSet, flow.EvWorkstreamMergeSet, flow.EvReleaseSlotTaken, flow.EvReleaseClaimed)
		})
	}
}

func TestServeConfigDispatcher(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "tracker.db")
	config := filepath.Join(dir, "config.json")
	issuer := oidctest.New(t)
	userToken := oidctest.Sign(t, "RS256", "first", map[string]any{
		"iss": issuer.URL, "aud": "metronome", "exp": time.Now().Add(time.Hour).Unix(), "sub": "pat-id", "preferred_username": "pat",
	})
	t.Setenv("METRONOME_TOKEN", userToken)
	cmd := []string{"sh", "-ec", `test "$METRONOME_ACTOR" = builder; test "$METRONOME_RUN_AS" = pat; test -z "${METRONOME_TOKEN-}"; test -n "$METRONOME_RUN_TOKEN"; "$1" report; if [ "$METRONOME_RUN_ID" = R1 ]; then printf '%s\n' example > "$METRONOME_BRANCH_FILE"; else exec "$1" trap "$2/ready" "$2/signal"; fi`, "sh", helper(t)[0], dir}
	argv, _ := json.Marshal(cmd)
	data := fmt.Sprintf(`{"version":1,"actor":"pat","workstreams":[{"name":"default","dispatch":[{"name":"build","runner":"example","assigned":true,"actor":"builder","idle":"5ms","max_idle":"10ms","command":%s}]}]}`, argv)
	if err := os.WriteFile(config, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	started := make(chan string, 1)
	done := make(chan struct{})
	var log runOutputBuffer
	var code int
	go func() {
		defer close(done)
		code = cli.Run(ctx, []string{"serve", "--config", config, "--addr", "127.0.0.1:0", "--db", db,
			"--auth-issuer", issuer.URL, "--auth-audience", "metronome", "--auth-client-id", "example-cli", "--auth-actor-claim", "preferred_username"}, serveOutput{&log, started}, &log)
	}()
	defer func() { cancel(); <-done }()
	var address string
	select {
	case address = <-started:
	case <-ctx.Done():
		t.Fatal(log.String())
	}
	client := api.Client{BaseURL: address, Token: func(context.Context) (string, error) { return userToken, nil }}
	waitFor(t, func() bool { return strings.Contains(log.String(), "no work (") })
	items := []flow.BacklogItem{
		{Ref: "ACME-1", Title: "Unassigned", Owner: "pat", PredictedTier: intp(1), Slices: []flow.SliceSpec{{Title: "Unassigned", Repo: "acme/app"}}},
		{Ref: "ACME-2", Title: "Assigned", Owner: "pat", PredictedTier: intp(1), Slices: []flow.SliceSpec{{Title: "First", Repo: "acme/app"}, {Title: "Second", Repo: "acme/app"}}},
	}
	for _, step := range []struct {
		path string
		body any
	}{
		{"/v1/backlog/sync", api.BacklogRequest{Items: items}},
		{"/v1/plan/start", api.PlanStartRequest{ItemID: "I1"}},
		{"/v1/items/I1/plan/approve", api.ApproveRequest{}},
		{"/v1/items/I2/assign", api.AssignRequest{Runner: "example"}},
		{"/v1/plan/start", api.PlanStartRequest{ItemID: "I2"}},
		{"/v1/items/I2/plan/approve", api.ApproveRequest{}},
	} {
		if err := client.Post(ctx, step.path, "", step.body, nil); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, func() bool { return fileExists(filepath.Join(dir, "ready")) })
	var run flow.Run
	if err := client.Get(ctx, "/v1/runs/R1", &run); err != nil || run.SliceID != "I2.1" || !run.Closed || run.ClosedReason != flow.CloseSubmitted {
		t.Fatalf("configured child did not submit assigned work: %+v, %v", run, err)
	}
	cancel()
	<-done
	if code != 0 || !fileExists(filepath.Join(dir, "signal")) {
		t.Fatal(code, log.String())
	}
	database, err := store.OpenSQLite(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	events, err := database.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var reasons []string
	reports := 0
	for _, event := range events {
		if event.Type == flow.EvHeartbeat && event.Actor == "builder" {
			reports++
			if event.Auth == nil || event.Auth.RunToken == "" || event.Auth.Subject != "" {
				t.Fatal("configured dispatcher report did not use the internal claim's run token")
			}
		}
		if event.Type == flow.EvRunClosed {
			var close struct{ Reason string }
			if err := json.Unmarshal(event.Data, &close); err != nil {
				t.Fatal(err)
			}
			reasons = append(reasons, close.Reason)
		}
	}
	if reports != 2 || !slices.Equal(reasons, []string{flow.CloseSubmitted, flow.CloseReleased}) {
		t.Fatal(reports, reasons, log.String())
	}
}

func TestServeConfigPlanningDispatcher(t *testing.T) {
	for _, test := range []struct {
		name   string
		signIn bool
	}{
		{"no sign-in", false},
		{"signed in", true},
	} {
		t.Run(test.name, func(t *testing.T) { testServeConfigPlanningDispatcher(t, test.signIn) })
	}
}

func TestServeAnonymousDispatchDiagnostic(t *testing.T) {
	for _, test := range []struct{ name, script, detail string }{
		{"visible", `echo "open config.yaml: no such file" >&2; exit 3`, "released, command exited 3: open config.yaml: no such file"},
		{"secret omitted", `echo first >&2; echo "$METRONOME_TEST_TOKEN" >&2; exit 3`, "released, command exited 3"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("METRONOME_TEST_TOKEN", "example-secret-value")
			dir := t.TempDir()
			issuer := oidctest.New(t)
			token := oidctest.Sign(t, "RS256", "first", map[string]any{
				"iss": issuer.URL, "aud": "metronome", "exp": time.Now().Add(time.Hour).Unix(), "sub": "pat-id", "preferred_username": "pat",
			})
			argv, err := json.Marshal([]string{"sh", "-c", test.script})
			if err != nil {
				t.Fatal(err)
			}
			config := filepath.Join(dir, "config.json")
			data := fmt.Sprintf(`{"version":1,"actor":"pat","workstreams":[{"name":"default","dispatch":[{"name":"plan","stage":"plan","runner":"example","actor":"pat","idle":"5ms","max_idle":"10ms","max_failures":1,"command":%s}]}]}`, argv)
			if err := os.WriteFile(config, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			started, done := make(chan string, 1), make(chan int, 1)
			var log runOutputBuffer
			go func() {
				done <- cli.Run(ctx, []string{"serve", "--config", config, "--addr", "127.0.0.1:0", "--db", filepath.Join(dir, "tracker.db"),
					"--auth-issuer", issuer.URL, "--auth-audience", "metronome", "--auth-client-id", "example-cli", "--auth-actor-claim", "preferred_username", "--auth-anonymous-reads"}, serveOutput{&log, started}, &log)
			}()
			defer func() {
				cancel()
				if code := <-done; code != 0 {
					t.Errorf("serve exited %d: %s", code, log.String())
				}
			}()
			var address string
			select {
			case address = <-started:
			case <-ctx.Done():
				t.Fatal(log.String())
			}
			waitFor(t, func() bool { return strings.Contains(log.String(), "no work (") })
			owner := api.Client{BaseURL: address, Token: func(context.Context) (string, error) { return token, nil }}
			if err := owner.Post(ctx, "/v1/backlog/sync", "", api.BacklogRequest{Items: []flow.BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "pat"}}}, nil); err != nil {
				t.Fatal(err)
			}
			anonymous := api.Client{BaseURL: address}
			var board api.Board
			waitFor(t, func() bool {
				return anonymous.Get(ctx, "/v1/board", &board) == nil && len(board.Loops) == 1 && board.Loops[0].State == "stopped"
			})
			want := "stopped after 1 consecutive failed runs; last: R1 (" + test.detail + "); fix the command and restart"
			if got := board.Loops[0].LastError; got != want {
				t.Fatalf("anonymous board LastError = %q, want %q", got, want)
			}
		})
	}
}

func testServeConfigPlanningDispatcher(t *testing.T, signIn bool) {
	t.Helper()
	dir := t.TempDir()
	db := filepath.Join(dir, "tracker.db")
	config := filepath.Join(dir, "config.json")
	argv, err := json.Marshal(helper(t, "plan", `[{"title":"Export","repo":"acme/app"}]`))
	if err != nil {
		t.Fatal(err)
	}
	data := fmt.Sprintf(`{"version":1,"actor":"pat","workstreams":[{"name":"default","dispatch":[{"name":"plan","stage":"plan","runner":"example","actor":"pat","idle":"5ms","max_idle":"10ms","command":%s}]}]}`, argv)
	if err := os.WriteFile(config, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"serve", "--addr", "127.0.0.1:0", "--db", db, "--config", config}
	client := api.Client{Actor: "pat"}
	var ownerAuth *flow.EventAuth
	if signIn {
		issuer := oidctest.New(t)
		ownerAuth = &flow.EventAuth{Issuer: issuer.URL, Subject: "pat-id"}
		token := oidctest.Sign(t, "RS256", "first", map[string]any{
			"iss": ownerAuth.Issuer, "aud": "metronome", "exp": time.Now().Add(time.Hour).Unix(),
			"sub": ownerAuth.Subject, "preferred_username": client.Actor,
		})
		client.Token = func(context.Context) (string, error) { return token, nil }
		args = append(args, "--auth-issuer", issuer.URL, "--auth-audience", "metronome",
			"--auth-client-id", "example-cli", "--auth-actor-claim", "preferred_username")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	started, done := make(chan string, 1), make(chan struct{})
	var log runOutputBuffer
	var code int
	go func() {
		defer close(done)
		code = cli.Run(ctx, args, serveOutput{&log, started}, &log)
	}()
	defer func() { cancel(); <-done }()
	select {
	case client.BaseURL = <-started:
	case <-ctx.Done():
		t.Fatal(log.String())
	}
	waitFor(t, func() bool { return strings.Contains(log.String(), "no work (") })
	if err := client.Post(ctx, "/v1/backlog/sync", "", api.BacklogRequest{Items: []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat"}}}, nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return strings.Contains(log.String(), "proposed plan for I1") })
	if err := client.Post(ctx, "/v1/items/I1/plan/approve", "approve", api.ApproveRequest{}, nil); err != nil {
		t.Fatal(err)
	}
	cancel()
	<-done
	if code != 0 {
		t.Fatal(code, log.String())
	}
	database, err := store.OpenSQLite(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	events, err := database.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	requirePlanProposalAudit(t, events, "R1", "example", "pat", flow.EventAuth{}, true)
	approved := 0
	for _, event := range events {
		if event.Type != flow.EvPlanApproved {
			continue
		}
		approved++
		if event.Actor != client.Actor || !reflect.DeepEqual(event.Auth, ownerAuth) {
			t.Fatal("plan approval did not record the owner's non-run identity")
		}
	}
	if approved != 1 {
		t.Fatalf("got %d plan approval events, want 1", approved)
	}
}

func TestServeGitHubPollAdoptsConfiguredForks(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	config := filepath.Join(dir, "instance.json")
	if err := os.WriteFile(config, []byte(`{"version":1,"actor":"pat","forks":{"acme/app":"example/app"},"workstreams":[{"name":"default","adopt_label":"metronome:adopt"}],"github_poll":{"every":"10ms","adopt_repos":["acme/app"]}}`), 0600); err != nil {
		t.Fatal(err)
	}
	labelled, linked := adoptablePR(), adoptablePR()
	for _, pr := range []*github.PullRequest{labelled, linked} {
		pr.CrossRepository = true
		pr.HeadRepo = "example/app"
	}
	linked.Number, linked.HeadRef, linked.Labels = 13, "linked", nil
	prs := adoptionPRs{12: labelled, 13: linked}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	var log runOutputBuffer
	started := make(chan string, 1)
	done := make(chan int, 1)
	go func() {
		done <- cli.RunWithDeps(ctx, []string{"serve", "--addr", "127.0.0.1:0", "--db", filepath.Join(dir, "metronome.db"), "--config", config}, serveOutput{&log, started}, &log, cli.Deps{PullRequests: prs, GitHub: prs})
	}()
	defer func() {
		cancel()
		if code := <-done; code != 0 || t.Failed() {
			t.Logf("serve exited %d: %s", code, log.String())
			if code != 0 {
				t.Fail()
			}
		}
	}()
	var address string
	select {
	case address = <-started:
	case <-ctx.Done():
		t.Fatal("serve did not start")
	}
	client := api.Client{BaseURL: address, Actor: "pat"}
	waitFor(t, func() bool { return client.Get(ctx, "/v1/board", new(api.Board)) == nil })
	e := &env{t: t, dir: dir, url: address}
	backlog := e.file("backlog.json", api.BacklogRequest{Items: []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat", PRs: []string{"acme/app#13"}}}})
	e.ok("pat", "backlog", "sync", backlog)
	waitFor(t, func() bool {
		board := e.board()
		if len(board.Slices) != 2 {
			return false
		}
		for _, sl := range board.Slices {
			if sl.PushRepo != "example/app" || sl.PR == nil || sl.Status != flow.SliceInReview {
				return false
			}
		}
		return true
	})
}

func TestServeGitHubPollDiscoversUnlinkedBranchPR(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	config := filepath.Join(dir, "instance.json")
	if err := os.WriteFile(config, []byte(`{"version":1,"actor":"pat","github_poll":{"every":"10ms"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	var log runOutputBuffer
	started := make(chan string, 1)
	done := make(chan int, 1)
	source := discoveringPRs{calls: make(chan string, 1)}
	go func() {
		done <- cli.RunWithDeps(ctx, []string{"serve", "--addr", "127.0.0.1:0", "--db", filepath.Join(dir, "metronome.db"), "--config", config}, serveOutput{&log, started}, &log, cli.Deps{GitHub: source})
	}()
	defer func() {
		cancel()
		if code := <-done; code != 0 || t.Failed() {
			t.Logf("serve exited %d: %s", code, log.String())
			if code != 0 {
				t.Fail()
			}
		}
	}()
	var address string
	select {
	case address = <-started:
	case <-ctx.Done():
		t.Fatal("serve did not start")
	}
	client := api.Client{BaseURL: address, Actor: "pat"}
	waitFor(t, func() bool { return client.Get(ctx, "/v1/board", new(api.Board)) == nil })
	e := &env{t: t, dir: dir, url: address}
	submitBranchWithoutPR(e)
	select {
	case got := <-source.calls:
		if got != "acme/app metronome/I1.1" {
			t.Fatal(got)
		}
	case <-ctx.Done():
		t.Fatal("supervised poll did not use branch discovery")
	}
	waitFor(t, func() bool {
		board := e.board()
		return len(board.Slices) == 1 && board.Slices[0].PR != nil && board.Slices[0].PR.Number == 42
	})
}

func TestServeConfig(t *testing.T) {
	dir := t.TempDir()
	db, config := filepath.Join(dir, "metronome.db"), filepath.Join(dir, "instance.json")
	counter, published := filepath.Join(dir, "counter"), filepath.Join(dir, "published")
	const logo = `<svg xmlns="http://www.w3.org/2000/svg"/>`
	if err := os.WriteFile(filepath.Join(dir, "logo.svg"), []byte(logo), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("METRONOME_TEST_SECRET", "s3cret")
	t.Setenv("METRONOME_TOKEN", "example-personal-bearer")
	t.Setenv("METRONOME_RUN_TOKEN", "example-run-bearer")
	t.Setenv("METRONOME_SLACK_BOT_TOKEN", "slack-token-sentinel")
	t.Setenv("METRONOME_SLACK_APP_TOKEN", "slack-app-sentinel")
	writeConfig := func(text string) {
		t.Helper()
		if err := os.WriteFile(config, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	noCredentials := `test "${METRONOME_TOKEN-unset}:${METRONOME_RUN_TOKEN-unset}:${METRONOME_SLACK_BOT_TOKEN-unset}:${METRONOME_SLACK_APP_TOKEN-unset}:${METRONOME_CREDENTIALS-}" = unset:unset:unset:unset:none; `
	command := []string{"sh", "-ec", noCredentials + `if [ ! -f "$1" ]; then touch "$1"; exit 1; fi; test "$METRONOME_TEST_SECRET" = s3cret; printf '%s\n' '{"items":[{"ref":"ACME-1","title":"first","owner":"pat"}]}'`, "sh", counter}
	intake, _ := json.Marshal(command)
	publish, _ := json.Marshal([]string{"sh", "-ec", noCredentials + `cat >> "$1"`, "sh", published})
	writeConfig(fmt.Sprintf(`{"version":1,"actor":"pat","operators":["ops"],"branding":{"logo":"logo.svg"},"workstreams":[{"name":"example","run_as":"svc-example","review":{"changes_requested":false,"quiet_period":"2m","trust":["pat","sam"]},"merge":{"on_behind":"ignore"},"limits":{"execute":2},"intake":{"actor":"source","every":"10ms","command":%s},"publish":[{"name":"board","every":"10ms","command":%s}]}],"github_poll":{"every":"10ms"}}`, intake, publish))
	start := func(check func(context.Context, *api.Client)) (string, string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		var out, errOut bytes.Buffer
		started := make(chan string, 1)
		done := make(chan int, 1)
		go func() {
			done <- cli.RunWithDeps(ctx, []string{"--as", "lee", "serve", "--addr", "127.0.0.1:0", "--db", db, "--config", config, "--tick", "1h"}, serveOutput{&out, started}, &errOut, cli.Deps{GitHub: branchPRs{}})
		}()
		func() {
			defer func() {
				cancel()
				if code := <-done; code != 0 {
					t.Errorf("serve: %d: %s", code, errOut.String())
				}
				if t.Failed() {
					t.Logf("serve logs: %.2000s\n%.2000s", out.String(), errOut.String())
				}
			}()
			select {
			case address := <-started:
				check(ctx, &api.Client{BaseURL: address, Actor: "pat"})
			case <-ctx.Done():
				t.Error("serve did not start")
			}
		}()
		return out.String(), errOut.String()
	}
	waitFor := func(ctx context.Context, condition func() bool) {
		t.Helper()
		for !condition() {
			select {
			case <-ctx.Done():
				t.Fatal("condition not met")
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	out, errOut := start(func(ctx context.Context, client *api.Client) {
		waitFor(ctx, func() bool {
			var board api.Board
			return client.Get(ctx, "/v1/board?workstream=example", &board) == nil && len(board.Items) == 1
		})
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, client.BaseURL+"/brand/logo", nil)
		if err != nil {
			t.Fatal(err)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		data, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != http.StatusOK || string(data) != logo {
			t.Fatalf("relative logo: %d %q %v", res.StatusCode, data, err)
		}
		if err := client.Post(ctx, "/v1/plan/start", "", api.PlanStartRequest{Workstream: "example"}, nil); err != nil {
			t.Fatal(err)
		}
		waitFor(ctx, func() bool {
			data, _ := os.ReadFile(published)
			return strings.Contains(string(data), `"ref":"ACME-1"`) && strings.Contains(string(data), `"transition":"planning"`)
		})
		limit := 7
		if err := client.Post(ctx, "/v1/workstreams/example/limits", "", flow.PartialLimits{Plan: &limit}, nil); err != nil {
			t.Fatal(err)
		}
		operator := &api.Client{BaseURL: client.BaseURL, Actor: "ops"}
		if err := operator.Post(ctx, "/v1/items/I1/owner", "", api.ItemOwnerRequest{Owner: "sam"}, nil); err != nil {
			t.Fatal(err)
		}
		if err := client.Post(ctx, "/v1/items/I1/owner", "", api.ItemOwnerRequest{Owner: "lee"}, nil); flow.CodeOf(err) != flow.CodeForbidden {
			t.Fatalf("instance actor implicitly changed owner: %v", err)
		}
		items := []flow.BacklogItem{{Ref: "ACME-1", Title: "first", Owner: "lee"}}
		for _, actor := range []string{"lee", "pat", "source"} {
			caller := &api.Client{BaseURL: client.BaseURL, Actor: actor}
			items[0].Owner = actor
			if actor == "pat" {
				items[0].Owner = "ops"
			}
			var result flow.Result
			if err := caller.Post(ctx, "/v1/backlog/intake", "", api.IntakeRequest{Workstream: "example", Items: &items}, &result); err != nil {
				t.Fatal(err)
			}
			if actor == "lee" {
				var board api.Board
				if err := client.Get(ctx, "/v1/board?workstream=example", &board); err != nil || len(board.Items) != 1 || board.Items[0].Owner != "sam" ||
					!strings.Contains(strings.Join(result.Notes, "\n"), "only the instance's intake or an operator can change owners") {
					t.Fatal(board.Items, result, err)
				}
			} else if !slices.ContainsFunc(result.Events, func(event flow.Event) bool { return event.Type == flow.EvItemOwnerChanged }) {
				t.Fatal(actor, result)
			}
		}
	})
	if !strings.Contains(errOut, "intake example: round 1 failed") || !strings.Contains(out, "intake example: round 2 ok") || !strings.Contains(out, "github poll: round 1 ok") || strings.Contains(out+errOut, "s3cret") {
		t.Fatal(out, errOut)
	}
	writeConfig(`{"version":1,"actor":"pat","workstreams":[{"name":"example","limits":{"execute":3}}]}`)
	var lastSeq int64
	identity := "svc-example"
	var repos []string
	check := func(ctx context.Context, client *api.Client) {
		waitFor(ctx, func() bool {
			var views []flow.WorkstreamView
			if client.Get(ctx, "/v1/workstreams", &views) != nil {
				return false
			}
			for _, view := range views {
				if view.Name == "example" && slices.Equal(view.Repos, repos) && view.Limits.Execute == 3 && view.Limits.Plan == 7 && view.RunAs == identity && !view.Review.ChangesRequested && view.Review.QuietSeconds == 120 && view.Review.Trust == "logins" && len(view.Review.Logins) == 2 && view.Merge.OnBehind == "ignore" && view.Merge.OnConflict == "rework" && view.Merge.OnRedAfterApproval == "rerun_then_rework" {
					return true
				}
			}
			return false
		})
		var ready struct {
			LastSeq int64 `json:"last_seq"`
		}
		if err := client.Get(ctx, "/readyz", &ready); err != nil {
			t.Fatal(err)
		}
		if lastSeq != 0 && ready.LastSeq != lastSeq {
			t.Fatalf("restart changed event sequence: %d -> %d", lastSeq, ready.LastSeq)
		}
		lastSeq = ready.LastSeq
	}
	start(check)
	start(check)
	identity, lastSeq = "", 0
	writeConfig(`{"version":1,"actor":"pat","workstreams":[{"name":"example","run_as":""}]}`)
	out, _ = start(check)
	if !strings.Contains(out, "config: workstream example run identity set") {
		t.Fatal(out)
	}
	repos, lastSeq = []string{"acme/app", "acme/web"}, 0
	writeConfig(`{"version":1,"actor":"pat","workstreams":[{"name":"example","repos":["Acme/Web","acme/app"]}]}`)
	out, _ = start(check)
	if !strings.Contains(out, "config: workstream example planning repos set") || strings.Contains(out, "run identity set") {
		t.Fatal(out)
	}
	out, _ = start(check)
	if !strings.Contains(out, "config: workstream example unchanged") || strings.Contains(out, "planning repos set") {
		t.Fatal(out)
	}
	repos, lastSeq = nil, 0
	writeConfig(`{"version":1,"actor":"pat","workstreams":[{"name":"example","repos":[]}]}`)
	out, _ = start(check)
	if !strings.Contains(out, "config: workstream example planning repos set") {
		t.Fatal(out)
	}
}

func TestServeConfigLoopHealth(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	db, config := filepath.Join(dir, "metronome.db"), filepath.Join(dir, "instance.json")
	token := "ghs_" + strings.Repeat("x", 24)
	data, err := json.Marshal(map[string]any{
		"version": 1, "actor": "pat", "workstreams": []any{
			map[string]any{"name": "example", "intake": map[string]any{"every": "1h",
				"command": []string{"printf", "%s", `{"items":[{"ref":"ACME-1","title":"One","owner":"pat"},{"ref":"ACME-2","title":"Two","owner":"pat"}]}`}}},
			map[string]any{"name": "team", "intake": map[string]any{"every": "1h",
				"command": []string{"sh", "-c", `printf '%s\n' "$1" >&2; exit 1`, "sh", token}},
				"publish": []any{map[string]any{"name": "board", "every": "1h", "command": []string{"false"}}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, data, 0600); err != nil {
		t.Fatal(err)
	}
	start := func(now time.Time, wantSummary string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		started, done := make(chan string, 1), make(chan int, 1)
		var output runOutputBuffer
		go func() {
			done <- cli.RunWithDeps(ctx, []string{"--as", "pat", "serve", "--addr", "127.0.0.1:0", "--db", db, "--config", config, "--tick", "1h"},
				serveOutput{&output, started}, &output, cli.Deps{Now: func() time.Time { return now }})
		}()
		defer func() {
			cancel()
			if code := <-done; code != 0 || strings.Contains(output.String(), token) {
				t.Error(code, output.String())
			}
		}()
		var address string
		select {
		case address = <-started:
		case <-ctx.Done():
			t.Fatal("service did not start")
		}
		client := api.Client{BaseURL: address, Actor: "pat"}
		var board api.Board
		waitFor(t, func() bool {
			return client.Get(ctx, "/v1/board", &board) == nil && len(board.Loops) == 3 &&
				board.Loops[0].State == "healthy" && board.Loops[1].State == "failing" && board.Loops[2].State == "healthy"
		})
		if board.LoopsSince == nil || *board.LoopsSince != now || board.Loops[0].Summary != wantSummary ||
			board.Loops[1].LastError != "command exited 1; nothing synced" || board.Loops[1].FailingSince != now ||
			board.Loops[2].Summary != "nothing to publish" || len(board.Items) != 2 {
			t.Fatalf("unexpected board health: %+v", board)
		}
		var out, errOut bytes.Buffer
		args := []string{"--server", address, "--as", "pat", "board"}
		if code := cli.Run(ctx, append(slices.Clone(args), "--json"), &out, &errOut); code != 0 || strings.Contains(out.String(), token) {
			t.Fatal(code, out.String(), errOut.String())
		}
		out.Reset()
		if code := cli.Run(ctx, args, &out, &errOut); code != 0 || !strings.Contains(out.String(), "loop health since ") ||
			!strings.Contains(out.String(), "intake team: failing for ") || !strings.Contains(out.String(), wantSummary) {
			t.Fatal(code, out.String(), errOut.String())
		}
		var events []flow.Event
		if err := client.Get(ctx, "/v1/events", &events); err != nil {
			t.Fatal(err)
		}
		var types []string
		for _, event := range events {
			types = append(types, event.Type)
		}
		if !slices.Equal(types, []string{flow.EvWorkstreamCreated, flow.EvOwnerAdded, flow.EvWorkstreamCreated, flow.EvOwnerAdded, flow.EvItemAdded, flow.EvItemAdded}) {
			t.Fatal(types)
		}
	}
	now := time.Now().UTC()
	start(now, "added 2 items")
	start(now.Add(time.Minute), "found nothing new")
}

func startStoredLoopService(t *testing.T, db, config string, data map[string]any, deps cli.Deps, extraArgs ...string) (api.Client, *runOutputBuffer, func()) {
	t.Helper()
	body, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, body, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	started, done := make(chan string, 1), make(chan int, 1)
	var log runOutputBuffer
	go func() {
		done <- cli.RunWithDeps(ctx, append([]string{"serve", "--config", config, "--addr", "127.0.0.1:0", "--db", db, "--tick", "1h"}, extraArgs...),
			serveOutput{&log, started}, &log, deps)
	}()
	stop := sync.OnceFunc(func() {
		cancel()
		if code := <-done; code != 0 {
			t.Errorf("serve exit %d: %s", code, log.String())
		}
	})
	t.Cleanup(stop)
	select {
	case address := <-started:
		client := api.Client{BaseURL: address, Actor: "owner"}
		waitFor(t, func() bool { return client.Get(ctx, "/v1/board", new(api.Board)) == nil })
		return client, &log, stop
	case code := <-done:
		done <- code
		t.Fatalf("service did not start: %s", log.String())
		return api.Client{}, nil, nil
	case <-time.After(10 * time.Second):
		t.Fatalf("service did not start: %s", log.String())
		return api.Client{}, nil, nil
	}
}

func runLoopCLI(t *testing.T, client api.Client, want int, args ...string) string {
	t.Helper()
	var out, errOut bytes.Buffer
	if code := cli.Run(t.Context(), append([]string{"--server", client.BaseURL, "--as", client.Actor}, args...), &out, &errOut); code != want {
		t.Fatalf("%v: exit %d != %d: %s%s", args, code, want, out.String(), errOut.String())
	}
	return out.String() + errOut.String()
}

func serveSecretFile(t *testing.T, name, value string) {
	t.Helper()
	t.Setenv(name, "")
	if err := os.Unsetenv(name); err != nil {
		t.Fatal("could not unset", name)
	}
	path := filepath.Join(t.TempDir(), "secret-fixture")
	if err := os.WriteFile(path, []byte(value), 0600); err != nil {
		t.Fatal("could not write fixture", name)
	}
	t.Setenv(name+"_FILE", path)
}

func waitServeReady(t *testing.T, client api.Client) {
	t.Helper()
	waitFor(t, func() bool {
		var status struct{ Status string }
		return client.Get(t.Context(), "/readyz", &status) == nil && status.Status == "ready"
	})
}

func TestServeStoredSource(t *testing.T) {
	dir := t.TempDir()
	// Match the control and token test values so the safety checks must reject them.
	const setPattern = `[a-z_\x01]+`
	data := map[string]any{
		"version": 1, "actor": "operator", "operators": []string{"operator"},
		"commands": []any{map[string]any{"name": "backlog", "kind": "intake",
			"command": []string{"sh", "-ec", `
				test -z "${METRONOME_PARAM_INHERITED-}"
				dataset="$METRONOME_PARAM_SET"
				case "$dataset" in
					beta) echo run >> "$1/beta.calls" ;;
					*) echo run >> "$1/alpha.calls" ;;
				esac
				case "$METRONOME_PARAM_SET" in
					fail) printf '%s\n' "$METRONOME_PARAM_SET" >&2; exit 1 ;;
					bad) printf 'not JSON' ;;
					changed) if [ -f "$1/alpha.next" ]; then read -r dataset < "$1/alpha.next"; fi ;;
				esac
				printf '{"items":[{"ref":"LEGACY-1","title":"Collision","owner":"owner"},{"ref":"%s-1","title":"Source","owner":"owner"}]}' "$dataset"`,
				"sh", dir},
			"params": []any{map[string]any{"name": "set", "pattern": setPattern, "required": true}}}},
		"workstreams": []any{map[string]any{"name": "default", "owners": []string{"owner"}, "limits": map[string]int{"ready": 3},
			"intake": map[string]any{"every": "20ms", "command": []string{"printf", "%s", `{"items":[{"ref":"LEGACY-1","title":"Legacy","owner":"owner"}]}`}}}},
	}
	t.Setenv("METRONOME_PARAM_INHERITED", "not for a stored child")
	client, log, _ := startStoredLoopService(t, filepath.Join(dir, "test.db"), filepath.Join(dir, "config.json"), data, cli.Deps{})
	ctx := t.Context()
	const path = "/v1/workstreams/default/sources"
	post := func(path string, value any) {
		t.Helper()
		if err := client.Post(ctx, path, "", value, nil); err != nil {
			t.Fatal(err)
		}
	}
	read := func() api.Board {
		t.Helper()
		var board api.Board
		if err := client.Get(ctx, "/v1/board", &board); err != nil {
			t.Fatal(err)
		}
		ready := 0
		for _, item := range board.Items {
			if item.Workstream == "default" && item.Status == flow.ItemReady {
				ready++
			}
		}
		if ready > 3 {
			t.Fatalf("default exceeded its Ready limit: %d", ready)
		}
		return board
	}
	health := func(name, state string, after int64) int64 {
		t.Helper()
		var revision int64
		waitFor(t, func() bool {
			for _, row := range read().Loops {
				if row.Target == name && row.Origin == "stored" && row.State == state && row.Revision > after {
					revision = row.Revision
					return state != "failing" || strings.Contains(row.LastError, "nothing synced")
				}
			}
			return false
		})
		return revision
	}
	waitFor(t, func() bool { return len(read().Items) == 1 })
	runLoopCLI(t, client, 2, "source", "add", "default", "alpha", "--", "printf")
	runLoopCLI(t, client, 2, "source", "add", "default", "alpha", "--command", "backlog", "--param", "set=alpha", "--no-params")
	runLoopCLI(t, client, 1, "source", "add", "default", "alpha", "--command", "missing")
	post(path, flow.SourceSpec{Name: "alpha", Command: "backlog", Every: "20ms", Params: map[string]string{"set": "alpha"}})
	rev := health("alpha", "healthy", 0)
	readEvents := func() []flow.Event {
		t.Helper()
		var events []flow.Event
		if err := client.Get(ctx, "/v1/events", &events); err != nil {
			t.Fatal(err)
		}
		return events
	}
	for _, invalid := range []struct {
		label, key, value, want string
	}{
		{"pattern", "set", "Bad", "invalid parameter"},
		{"control", "set", "bad\x01value", "invalid parameter"},
		{"token", "set", "ghs_" + strings.Repeat("a", 30), "invalid parameter"},
		{"undeclared", "extra", "extra-value", "undeclared parameter"},
	} {
		t.Run(invalid.label, func(t *testing.T) {
			params := map[string]string{invalid.key: invalid.value}
			quoted, err := json.Marshal(invalid.value)
			if err != nil {
				t.Fatal(err)
			}
			exposesValue := func(output string) bool {
				return strings.Contains(output, invalid.value) || strings.Contains(output, string(quoted[1:len(quoted)-1]))
			}
			checkRejection := func(output string) {
				t.Helper()
				if !strings.Contains(output, invalid.want) {
					t.Errorf("missing %q in rejection", invalid.want)
				}
				if exposesValue(output) {
					t.Error("rejection exposed the parameter value")
				}
			}
			before := len(readEvents())
			for _, attempt := range []struct {
				action, name, path string
				body               any
				flags              []string
			}{
				{"add", "invalid", path, flow.SourceSpec{Name: "invalid", Command: "backlog", Params: params}, []string{"--command", "backlog"}},
				{"set", "alpha", path + "/alpha", flow.SourcePatch{Params: &params}, nil},
			} {
				err := client.Post(ctx, attempt.path, "", attempt.body, nil)
				var status *api.StatusError
				if !errors.As(err, &status) || status.Code != http.StatusBadRequest {
					t.Fatalf("API %s did not return 400", attempt.action)
				}
				checkRejection(err.Error())
				args := slices.Concat([]string{"source", attempt.action, "default", attempt.name, "--param", invalid.key + "=" + invalid.value}, attempt.flags)
				checkRejection(runLoopCLI(t, client, 1, args...))
			}
			if after := len(readEvents()); after != before {
				t.Errorf("rejected source writes changed the event count: %d to %d", before, after)
			}
			var list []flow.StoredSource
			if err := client.Get(ctx, path, &list); err != nil || len(list) != 1 || list[0].Name != "alpha" ||
				list[0].Revision != rev || list[0].Params["set"] != "alpha" {
				t.Errorf("rejected source writes changed the stored source list or it could not be read: %v", err)
			}
			if exposesValue(log.String()) {
				t.Error("service log exposed the rejected parameter value")
			}
		})
	}
	runLoopCLI(t, client, 0, "source", "add", "default", "beta", "--command", "backlog", "--param", "set=beta", "--every", "20ms")
	health("beta", "healthy", 0)
	runLoopCLI(t, client, 0, "source", "set", "default", "alpha", "--param", "set=changed")
	rev = health("alpha", "healthy", rev)
	var list []flow.StoredSource
	if err := client.Get(ctx, path, &list); err != nil || len(list) != 2 || list[0].Revision != rev || list[0].Params["set"] != "changed" {
		t.Fatalf("stored source list = %+v, %v", list, err)
	}
	for _, args := range [][]string{{"source", "list", "default"}, {"source", "list", "default", "--json"}} {
		if got := runLoopCLI(t, client, 0, args...); !strings.Contains(got, "alpha") || !strings.Contains(got, "beta") {
			t.Fatal(got)
		}
	}
	beforeFailures := read()
	type itemState struct {
		source string
		status flow.ItemStatus
	}
	items := map[string]itemState{}
	for _, item := range beforeFailures.Items {
		if _, ok := items[item.Ref]; ok {
			t.Fatalf("duplicate ref %s", item.Ref)
		}
		items[item.Ref] = itemState{item.Source, item.Status}
	}
	want := map[string]itemState{
		"LEGACY-1":  {"", flow.ItemReady},
		"alpha-1":   {"alpha", flow.ItemShelved},
		"changed-1": {"alpha", flow.ItemReady},
		"beta-1":    {"beta", flow.ItemReady},
	}
	if !maps.Equal(items, want) {
		t.Fatalf("unexpected provenance or status: %v", items)
	}
	for _, value := range []string{"fail", "bad"} {
		post(path+"/alpha", map[string]any{"params": map[string]string{"set": value}})
		rev = health("alpha", "failing", rev)
		for _, ev := range readEvents() {
			if ev.Seq > rev {
				t.Fatalf("failed round synced: %+v", ev)
			}
		}
	}
	if strings.Contains(log.String(), "stored source default/alpha: fail\n") {
		t.Fatal("command logged a parameter verbatim")
	}
	post(path+"/alpha", map[string]any{"params": map[string]string{"set": "changed"}})
	health("alpha", "healthy", rev)
	runLoopCLI(t, client, 0, "source", "remove", "default", "alpha")
	waitFor(t, func() bool {
		for _, row := range read().Loops {
			if row.Origin == "stored" && row.Target == "alpha" {
				return false
			}
		}
		return true
	})
	calls := func(name string) int {
		t.Helper()
		body, err := os.ReadFile(filepath.Join(dir, name+".calls"))
		if err != nil {
			t.Fatal(err)
		}
		return bytes.Count(body, []byte("run\n"))
	}
	alphaCalls, betaCalls := calls("alpha"), calls("beta")
	var beforeRemovalProbe []flow.Event
	if err := client.Get(ctx, "/v1/events", &beforeRemovalProbe); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "alpha.next"), []byte("removed-probe\n"), 0600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return calls("beta") >= betaCalls+4 })
	if got := calls("alpha"); got != alphaCalls {
		t.Fatalf("removed source invoked again: %d to %d calls", alphaCalls, got)
	}
	var afterRemovalProbe []flow.Event
	if err := client.Get(ctx, "/v1/events", &afterRemovalProbe); err != nil || len(beforeRemovalProbe) != len(afterRemovalProbe) {
		t.Fatalf("new events after source removal: %d to %d, %v", len(beforeRemovalProbe), len(afterRemovalProbe), err)
	}
	for _, item := range read().Items {
		if item.Ref == "removed-probe-1" {
			t.Fatal("removed source imported its new dataset")
		}
	}
}

func TestServeStoredDispatcher(t *testing.T) {
	dir := t.TempDir()
	data := map[string]any{
		"version": 1, "actor": "operator",
		"commands": []any{
			map[string]any{"name": "worker", "kind": "dispatch", "actor": "builder", "command": []string{"sh", "-ec", `
				test "$METRONOME_ACTOR" = builder
				test "$METRONOME_STAGE" = plan
				test "$METRONOME_PARAM_MODE" = live
				printf '%s\n' "$$" > "$2/$METRONOME_RUN_ID.pid"
				exec "$1" trap "$2/$METRONOME_RUN_ID.ready" "$2/$METRONOME_RUN_ID.signal"`, "sh", helper(t)[0], dir},
				"params": []any{map[string]any{"name": "mode", "pattern": "live", "required": true}}},
			map[string]any{"name": "remote-worker", "kind": "dispatch", "actor": "builder", "command": []string{helper(t)[0], "remote-submit", dir}},
		},
		"workstreams": []any{map[string]any{"name": "default", "owners": []string{"owner"}}},
	}
	client, _, _ := startStoredLoopService(t, filepath.Join(dir, "test.db"), filepath.Join(dir, "config.json"), data, cli.Deps{})
	ctx := t.Context()
	const path = "/v1/workstreams/default/dispatchers"
	post := func(path string, value any) {
		t.Helper()
		if err := client.Post(ctx, path, "", value, nil); err != nil {
			t.Fatal(err)
		}
	}
	post("/v1/backlog/sync", api.BacklogRequest{Items: []flow.BacklogItem{
		{Ref: "ACME-1", Title: "One", Owner: "owner"},
		{Ref: "ACME-2", Title: "Two", Owner: "owner"},
		{Ref: "ACME-3", Title: "Three", Owner: "owner"},
		{Ref: "ACME-4", Title: "Four", Owner: "owner"},
	}})
	assign := func(id, runner string) {
		post("/v1/items/"+id+"/assign", api.AssignRequest{Runner: runner})
	}
	assign("I1", "first")
	assign("I2", "first")
	assign("I3", "second")
	runLoopCLI(t, client, 0, "dispatcher", "add", "default", "alpha", "--command", "worker",
		"--param", "mode=live", "--every", "17s", "--runner", "first", "--stage", "plan",
		"--assigned", "--concurrency", "2", "--idle", "5ms", "--max-idle", "10ms", "--max-failures", "2")
	got := runLoopCLI(t, client, 0, "dispatcher", "list", "default", "--json")
	var list []flow.StoredDispatcher
	if err := json.Unmarshal([]byte(got), &list); err != nil || len(list) != 1 {
		t.Fatalf("dispatcher list = %s; %v", got, err)
	}
	first := list[0]
	if first.Name != "alpha" || first.Command != "worker" || first.Every != "17s" || first.Params["mode"] != "live" ||
		first.DispatcherSettings != (flow.DispatcherSettings{Runner: "first", Stage: "plan", Assigned: true,
			Concurrency: 2, Idle: "5ms", MaxIdle: "10ms", MaxFailures: 2}) {
		t.Fatalf("dispatcher settings did not round-trip: %+v", first)
	}
	ready := func(id string) bool { return fileExists(filepath.Join(dir, id+".ready")) }
	waitFor(t, func() bool { return ready("R1") && ready("R2") })
	assertRun := func(id, runner string, closed bool) {
		t.Helper()
		var run flow.Run
		if err := client.Get(ctx, "/v1/runs/"+id, &run); err != nil || run.Closed != closed || run.RunnerID != runner {
			t.Fatalf("run %s = %+v, %v", id, run, err)
		}
	}
	assertStopped := func(id, runner string) {
		t.Helper()
		assertRun(id, runner, true)
		signal, err := os.ReadFile(filepath.Join(dir, id+".signal"))
		if err != nil || string(signal) != syscall.SIGTERM.String() {
			t.Fatalf("run %s did not exit on TERM: %q, %v", id, signal, err)
		}
		var pid int
		body, err := os.ReadFile(filepath.Join(dir, id+".pid"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fmt.Sscan(string(body), &pid); err != nil || pid <= 1 || syscall.Kill(pid, 0) != syscall.ESRCH {
			t.Fatalf("old child %s still exists: pid=%d err=%v", id, pid, err)
		}
	}
	assertRun("R1", "first", false)
	assertRun("R2", "first", false)
	post(path+"/alpha", map[string]string{"runner": "second"})
	waitFor(t, func() bool { return ready("R3") })
	assertStopped("R1", "first")
	assertStopped("R2", "first")
	assertRun("R3", "second", false)
	var board api.Board
	if err := client.Get(ctx, "/v1/board", &board); err != nil || len(board.Loops) != 1 || board.Loops[0].Revision <= first.Revision ||
		board.Loops[0].Origin != "stored" || board.Loops[0].EverySeconds != 17 || board.Loops[0].Stage != "plan" {
		t.Fatalf("replacement health = %+v, %v", board.Loops, err)
	}
	runLoopCLI(t, client, 0, "dispatcher", "remove", "default", "alpha")
	waitFor(t, func() bool { return client.Get(ctx, "/v1/board", &board) == nil && len(board.Loops) == 0 })
	assertStopped("R3", "second")
	assign("I4", "second")
	time.Sleep(45 * time.Millisecond)
	var events []flow.Event
	if err := client.Get(ctx, "/v1/events", &events); err != nil {
		t.Fatal(err)
	}
	claims := 0
	for _, ev := range events {
		if ev.Type == flow.EvPlanClaimed {
			claims++
			if ev.Actor != "builder" {
				t.Fatalf("claim used the wrong actor: %+v", ev)
			}
		}
	}
	if claims != 3 {
		t.Fatalf("got %d claims, want exactly 3", claims)
	}
	if err := os.WriteFile(filepath.Join(dir, "state"), []byte("failed"), 0600); err != nil {
		t.Fatal(err)
	}
	runLoopCLI(t, client, 0, "dispatcher", "add", "default", "remote", "--command", "remote-worker",
		"--runner", "second", "--stage", "plan", "--assigned", "--remote", "--poll", "5ms", "--max-failures", "1")
	waitFor(t, func() bool {
		return fileExists(filepath.Join(dir, "polls")) && client.Get(ctx, "/v1/board", &board) == nil &&
			len(board.Loops) == 1 && board.Loops[0].State == "stopped"
	})
	post(path+"/remote/remove", struct{}{})
	waitFor(t, func() bool { return client.Get(ctx, "/v1/board", &board) == nil && len(board.Loops) == 0 })
}

func TestServeStoredDispatcherRelease(t *testing.T) {
	const (
		actor    = "releaser"
		runner   = "deploy"
		summary  = "Deployment verified"
		evidence = "https://example.com/deployments/42"
	)
	report, err := json.Marshal(flow.ReleaseReport{Outcome: "released", Summary: summary, Evidence: evidence})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	data := map[string]any{
		"version": 1, "actor": "operator",
		"commands": []any{map[string]any{
			"name": "deployment", "kind": "dispatch", "actor": actor, "command": helper(t, "release-report", string(report)),
		}},
		"workstreams": []any{map[string]any{"name": "default", "owners": []string{"owner"}}},
	}
	client, _, _ := startStoredLoopService(t, filepath.Join(dir, "test.db"), filepath.Join(dir, "config.json"), data, cli.Deps{})
	seedRelease(&env{t: t, dir: dir, url: client.BaseURL})
	runLoopCLI(t, client, 0, "dispatcher", "add", "default", "deploy", "--command", "deployment", "--runner", runner, "--stage", "release")
	ctx := t.Context()
	var board api.Board
	waitFor(t, func() bool {
		board = api.Board{}
		return client.Get(ctx, "/v1/board", &board) == nil && len(board.Items) == 1 && board.Items[0].LastRelease != nil &&
			len(board.Loops) == 1 && board.Loops[0].State == "healthy"
	})
	loop := board.Loops[0]
	if loop.Name != "stored dispatch default/deploy" || loop.Kind != "dispatch" || loop.Origin != "stored" || loop.Stage != "release" || loop.Failures != 0 {
		t.Fatalf("release dispatcher health = %+v", loop)
	}
	item := board.Items[0]
	if item.ID != "I1" || item.Status != flow.ItemReleasing || !item.HoldsRelease || item.LastRelease.Outcome != "released" ||
		item.LastRelease.Summary != summary || item.LastRelease.Evidence != evidence || item.ReleaseSignoff == "" || len(board.ReleaseRuns) != 0 {
		t.Fatalf("item awaiting owner sign-off = %+v; active release runs = %+v", item, board.ReleaseRuns)
	}
	if !slices.ContainsFunc(board.Flags, func(flag flow.Flag) bool {
		return flag.ID == item.ReleaseSignoff && flag.Owner == item.Owner && flag.Ask == flow.AskVerify && !flag.Closed
	}) {
		t.Fatalf("no pending owner sign-off in %+v", board.Flags)
	}
	runLoopCLI(t, client, 0, "dispatcher", "remove", "default", "deploy")
	waitFor(t, func() bool { return client.Get(ctx, "/v1/board", &board) == nil && len(board.Loops) == 0 })
	var events []flow.Event
	if err := client.Get(ctx, "/v1/events", &events); err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for _, event := range events {
		if event.Type != flow.EvReleaseClaimed && event.Type != flow.EvReleaseReported {
			continue
		}
		counts[event.Type]++
		var target struct {
			ItemID string `json:"item_id"`
			RunID  string `json:"run_id"`
		}
		if err := json.Unmarshal(event.Data, &target); err != nil || event.Actor != actor || target.ItemID != item.ID || target.RunID != "R2" {
			t.Fatalf("unexpected %s: actor %s, target %+v, decode error %v", event.Type, event.Actor, target, err)
		}
	}
	if counts[flow.EvReleaseClaimed] != 1 || counts[flow.EvReleaseReported] != 1 {
		t.Fatalf("expected one release claim and report, got %v", counts)
	}
	var run flow.Run
	if err := client.Get(ctx, "/v1/runs/R2", &run); err != nil || run.ItemID != item.ID || run.Stage != "release" ||
		run.RunnerID != runner || !run.Closed || run.ClosedReason != flow.CloseReported {
		t.Fatalf("release run = %+v, %v", run, err)
	}
}

func TestServeStoredDispatcherOpensPR(t *testing.T) {
	dir := t.TempDir()
	data := map[string]any{
		"version": 1, "actor": "operator",
		"commands": []any{
			map[string]any{"name": "worker", "kind": "dispatch", "actor": "builder", "command": []string{helper(t)[0], "remote-submit", dir}},
			map[string]any{"name": "backlog", "kind": "intake", "command": []string{"printf", "%s", `{"items":[]}`}},
		},
		"workstreams": []any{map[string]any{"name": "default", "owners": []string{"owner"},
			"dispatch": []any{map[string]any{"name": "configured", "runner": "example", "assigned": true, "command": []string{"false"}}}}},
	}
	pr := new(recordingPR)
	client, log, stop := startStoredLoopService(t, filepath.Join(dir, "test.db"), filepath.Join(dir, "config.json"), data,
		cli.Deps{GitHub: pr, PROpener: pr})
	ctx := t.Context()
	const path = "/v1/workstreams/default/dispatchers"
	readEvents := func() []flow.Event {
		t.Helper()
		var events []flow.Event
		if err := client.Get(ctx, "/v1/events", &events); err != nil {
			t.Fatal(err)
		}
		return events
	}
	for _, invalid := range []struct {
		name  string
		args  string
		patch map[string]any
		want  string
		code  int
	}{
		{"invalid", "--poll 1s", map[string]any{"poll": "1s"}, "requires remote", 2},
		{"invalid", "--pr-base stable", map[string]any{"pr_base": "stable"}, "require open-pr", 2},
		{"invalid", "--draft", map[string]any{"draft": true}, "require open-pr", 2},
		{"invalid", "--open-pr --stage plan", map[string]any{"open_pr": true, "stage": "plan"}, "requires stage execute", 2},
		{"invalid", "--idle 2s --max-idle 1s", map[string]any{"idle": "2s", "max_idle": "1s"}, "idle <= max-idle", 2},
		{"invalid", "--concurrency 65", map[string]any{"concurrency": 65}, "concurrency must be 1 to 64", 2},
		{"invalid", "--max-failures 0", map[string]any{"max_failures": 0}, "max-failures must be positive", 2},
		{"invalid", "-- sh -c x", map[string]any{"command": []string{"sh", "-c", "x"}}, "raw commands are not accepted", 2},
		{"invalid", "", map[string]any{"command": "missing"}, "not registered", 1},
		{"invalid", "", map[string]any{"command": "backlog"}, "not registered for dispatch", 1},
		{"configured", "", nil, "configured loop", 1},
	} {
		body := map[string]any{"name": invalid.name, "runner": "builder", "command": "worker"}
		maps.Copy(body, invalid.patch)
		before := len(readEvents())
		err := client.Post(ctx, path, "", body, nil)
		var status *api.StatusError
		if !errors.As(err, &status) || status.Code != 400 || !strings.Contains(err.Error(), invalid.want) {
			t.Fatalf("add %v returned %v", body, err)
		}
		args := []string{"dispatcher", "add", "default", invalid.name, "--runner", "builder"}
		if command, ok := body["command"].(string); ok {
			args = append(args, "--command", command)
		}
		args = append(args, strings.Fields(invalid.args)...)
		if got := runLoopCLI(t, client, invalid.code, args...); !strings.Contains(got, invalid.want) {
			t.Fatalf("CLI %v returned %q", args, got)
		}
		if after := len(readEvents()); after != before {
			t.Fatalf("invalid dispatcher %v changed the log: %d to %d", body, before, after)
		}
	}
	for _, step := range []struct {
		path string
		body any
	}{
		{"/v1/backlog/sync", api.BacklogRequest{Items: []flow.BacklogItem{{
			Ref: "ACME-1", Title: "Example", Owner: "owner", Slices: []flow.SliceSpec{{Title: "Example", Repo: "acme/app"}},
		}}}},
		{"/v1/plan/start", api.PlanStartRequest{ItemID: "I1"}},
		{"/v1/items/I1/plan/approve", api.ApproveRequest{}},
		{"/v1/items/I1/assign", api.AssignRequest{Runner: "builder"}},
	} {
		if err := client.Post(ctx, step.path, "", step.body, nil); err != nil {
			t.Fatal(err)
		}
	}
	for name, value := range map[string]string{"state": "succeeded", "branch": "example-branch\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	runLoopCLI(t, client, 0, "dispatcher", "add", "default", "pr", "--command", "worker",
		"--runner", "builder", "--assigned", "--remote", "--poll", "7ms", "--every", "17s",
		"--open-pr", "--pr-base", "stable", "--draft")
	got := runLoopCLI(t, client, 0, "dispatcher", "list", "default", "--json")
	var list []flow.StoredDispatcher
	if err := json.Unmarshal([]byte(got), &list); err != nil || len(list) != 1 || !list[0].OpenPR || !list[0].Draft ||
		list[0].PRBase != "stable" || !list[0].Remote || list[0].Poll != "7ms" || list[0].Stage != "execute" || list[0].Every != "17s" {
		t.Fatalf("remote and PR settings did not round-trip: %s; %v", got, err)
	}
	waitFor(t, func() bool { return strings.Contains(log.String(), "opened PR acme/app#4") })
	var run flow.Run
	if err := client.Get(ctx, "/v1/runs/R1", &run); err != nil || !run.Closed || run.ClosedReason != flow.CloseSubmitted ||
		!fileExists(filepath.Join(dir, "polls")) {
		t.Fatalf("stored remote dispatcher did not poll and submit: %+v, %v", run, err)
	}
	if err := client.Post(ctx, path+"/pr/remove", "", struct{}{}, nil); err != nil {
		t.Fatal(err)
	}
	stop()
	if pr.creates != 1 || pr.defaults != 0 || pr.repo != "acme/app" || pr.pr.Head != "example-branch" || pr.pr.Base != "stable" || !pr.pr.Draft {
		t.Fatalf("unexpected stored dispatcher PR: %+v", pr)
	}
}

func TestServeStoredOwnersRestartAndClash(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	db, config := filepath.Join(dir, "test.db"), filepath.Join(dir, "config.json")
	const paramValue, executable = "clashsecret", "printf"
	ws := map[string]any{"name": "default", "owners": []string{"owner"}}
	data := map[string]any{"version": 1, "actor": "operator", "operators": []string{"operator"}, "workstreams": []any{ws},
		"commands": []any{map[string]any{"name": "backlog", "kind": "intake", "command": []string{executable, "%s", `{"items":[]}`},
			"params": []any{map[string]any{"name": "set", "pattern": "[a-z]+", "required": true}}}}}
	client, _, stop := startStoredLoopService(t, db, config, data, cli.Deps{})
	runLoopCLI(t, client, 0, "source", "add", "default", "alpha", "--command", "backlog", "--param", "set="+paramValue)
	runLoopCLI(t, client, 0, "workstream", "owners", "remove", "default", "owner")
	stop()
	ws["owners"] = []string{"owner", "new"}
	ws["publish"] = []any{
		map[string]any{"name": "alpha", "every": "1h", "command": []string{"false"}},
		map[string]any{"name": "beta", "every": "1h", "command": []string{"false"}},
	}
	client, log, stop := startStoredLoopService(t, db, config, data, cli.Deps{})
	ctx := t.Context()
	const base = "/v1/workstreams/default"
	var owners api.OwnersResponse
	if err := client.Get(ctx, base+"/owners", &owners); err != nil || len(owners.Owners) != 0 {
		t.Fatalf("revoked owner was reseeded: %+v, %v", owners, err)
	}
	runLoopCLI(t, client, 1, "source", "remove", "default", "alpha")
	client.Actor = "operator"
	runLoopCLI(t, client, 0, "workstream", "owners", "add", "default", "owner")
	runLoopCLI(t, client, 1, "source", "add", "default", "beta", "--command", "backlog", "--param", "set=beta")
	var board api.Board
	waitFor(t, func() bool {
		if client.Get(ctx, "/v1/board", &board) != nil || len(board.Loops) != 3 {
			return false
		}
		var alphaRan, betaHealthy bool
		for _, row := range board.Loops {
			if row.Origin == "config" && row.State == "healthy" {
				alphaRan = alphaRan || row.Target == "alpha" && !row.LastRunAt.IsZero()
				betaHealthy = betaHealthy || row.Target == "beta"
			}
		}
		return alphaRan && betaHealthy
	})
	idx := slices.IndexFunc(board.Loops, func(row supervise.LoopStatus) bool {
		return row.Origin == "stored" && row.Target == "alpha"
	})
	if idx < 0 {
		t.Fatal("stored alpha missing from loop health")
	}
	row := board.Loops[idx]
	if row.State != "stopped" || !row.LastRunAt.IsZero() || !strings.Contains(row.LastError, "a configured loop named alpha") {
		t.Fatalf("stored clash ran or lost its explanation: %+v", row)
	}
	stop()
	serviceLog := log.String()
	if strings.Contains(serviceLog, "stored source default/alpha started") ||
		strings.Contains(serviceLog, "stored source default/alphastarted") {
		t.Fatal("stored alpha started despite the configured name clash")
	}
	for _, value := range []string{paramValue, executable} {
		if strings.Contains(row.LastError, value) || strings.Contains(serviceLog, value) {
			t.Fatal("stored clash leaked registered command details in health or service logs")
		}
	}
}

func TestServeStoredMembersRestartAndClash(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	db, config := filepath.Join(dir, "test.db"), filepath.Join(dir, "config.json")
	ws := map[string]any{"name": "default", "owners": []string{"owner"}}
	other := map[string]any{"name": "team", "intake": map[string]any{"actor": "source", "every": "1h", "command": []string{"printf", "%s", `{"items":[]}`}},
		"dispatch": []any{map[string]any{"name": "configured", "actor": "file-dispatcher", "runner": "example", "assigned": true, "command": []string{"false"}}}}
	data := map[string]any{"version": 1, "actor": "instance", "operators": []string{"ops"}, "workstreams": []any{ws, other},
		"connectors": []any{map[string]any{"name": "feed", "kind": "http", "actor": "connector", "allowed_prefixes": []string{"https://example.com/"}}},
		"commands": []any{
			map[string]any{"name": "source", "kind": "intake", "actor": "registered-source", "command": []string{"true"}},
			map[string]any{"name": "builder", "kind": "dispatch", "actor": "registered-dispatcher", "command": []string{"true"}},
		}}
	client, _, stop := startStoredLoopService(t, db, config, data, cli.Deps{})
	ctx := t.Context()
	const base = "/v1/workstreams/default/members"
	memberEvents := func() []flow.Event {
		t.Helper()
		var events []flow.Event
		if err := client.Get(ctx, "/v1/events", &events); err != nil {
			t.Fatal(err)
		}
		return slices.DeleteFunc(events, func(event flow.Event) bool {
			return event.Type != flow.EvMemberAdded && event.Type != flow.EvMemberRemoved
		})
	}
	checkViews := func(want []flow.MemberView) {
		t.Helper()
		var list api.MembersResponse
		var board api.Board
		var streams []flow.WorkstreamView
		for path, value := range map[string]any{base: &list, "/v1/board?workstream=default": &board, "/v1/workstreams": &streams} {
			if err := client.Get(ctx, path, value); err != nil {
				t.Fatal(err)
			}
		}
		if len(board.Workstreams) != 1 || len(streams) != 2 || streams[0].Name != "default" ||
			!reflect.DeepEqual(list.Members, want) || !reflect.DeepEqual(board.Workstreams[0].Members, want) || !reflect.DeepEqual(streams[0].Members, want) {
			t.Fatalf("unexpected member views: list=%+v board=%+v streams=%+v; want %+v", list, board.Workstreams, streams, want)
		}
	}
	checkViews([]flow.MemberView{})
	for _, actor := range []string{"x", "z", "run-identity"} {
		runLoopCLI(t, client, 0, "workstream", "members", "add", "default", actor)
	}
	operator := client
	operator.Actor = "ops"
	runLoopCLI(t, operator, 0, "workstream", "set", "team", "--run-as", "run-identity")
	inactive := flow.MemberView{Actor: "run-identity", Runtime: true, Reason: "used as a workstream run_as identity"}
	checkViews([]flow.MemberView{inactive, {Actor: "x", Runtime: true, Active: true}, {Actor: "z", Runtime: true, Active: true}})
	for _, actor := range []string{"instance", "source", "connector", "registered-source", "registered-dispatcher", "file-dispatcher", "run-identity"} {
		t.Run("reserved/"+actor, func(t *testing.T) {
			var result flow.Result
			var status *api.StatusError
			err := client.Post(ctx, base+"/add", "", api.OwnerRequest{Actor: actor}, &result)
			if !errors.As(err, &status) || status.Code != http.StatusBadRequest || len(result.Events)+len(result.Notes) != 0 {
				t.Fatalf("expected invalid with no events or notes, got %+v, %v", result, err)
			}
		})
	}
	before := memberEvents()
	stop()
	ws["members"] = []string{"x", "y", "connector"}
	client, _, stop = startStoredLoopService(t, db, config, data, cli.Deps{})
	fileCollision := flow.MemberView{Actor: "connector", File: true, Reason: "reserved service identity"}
	fileOnly := flow.MemberView{Actor: "y", File: true, Active: true}
	runtimeOnly := flow.MemberView{Actor: "z", Runtime: true, Active: true}
	checkViews([]flow.MemberView{fileCollision, inactive, {Actor: "x", File: true, Runtime: true, Active: true}, fileOnly, runtimeOnly})
	for _, args := range [][]string{{"workstream", "show", "default"}, {"workstream", "members", "list", "default"}} {
		if out := runLoopCLI(t, client, 0, args...); !strings.Contains(out, "run-identity (inactive:") || !strings.Contains(out, "y") {
			t.Fatal(out)
		}
	}
	var shown flow.WorkstreamView
	if out := runLoopCLI(t, client, 0, "workstream", "show", "default", "--json"); json.Unmarshal([]byte(out), &shown) != nil ||
		!slices.Equal(shown.Owners, []string{"owner"}) || !shown.Members[2].File || !shown.Members[2].Runtime {
		t.Fatal(out)
	}
	runLoopCLI(t, client, 1, "workstream", "show", "missing")
	runLoopCLI(t, client, 2, "workstream", "show")
	if out := runLoopCLI(t, client, 1, "workstream", "members", "remove", "default", "y"); !strings.Contains(out, "instance file") || !reflect.DeepEqual(before, memberEvents()) {
		t.Fatal("file-only removal changed state or omitted source:", out)
	}
	if out := runLoopCLI(t, client, 0, "workstream", "members", "remove", "default", "x"); !strings.Contains(out, "file still lists") {
		t.Fatal(out)
	}
	checkViews([]flow.MemberView{fileCollision, inactive, {Actor: "x", File: true, Active: true}, fileOnly, runtimeOnly})
	stop()
	ws["members"] = []string{"y", "connector"}
	client, _, stop = startStoredLoopService(t, db, config, data, cli.Deps{})
	checkViews([]flow.MemberView{fileCollision, inactive, fileOnly, runtimeOnly})
	after := memberEvents()
	if len(after) != len(before)+1 || after[len(after)-1].Type != flow.EvMemberRemoved {
		t.Fatal(after)
	}
	stop()
	client, _, stop = startStoredLoopService(t, db, config, data, cli.Deps{})
	checkViews([]flow.MemberView{fileCollision, inactive, fileOnly, runtimeOnly})
	if !reflect.DeepEqual(after, memberEvents()) {
		t.Fatal("unchanged restart wrote member events")
	}
	stop()
}

func TestServeMembersRejectConnectorCredentials(t *testing.T) {
	for _, test := range []struct{ name, kind, token string }{
		{"captured HTTP", "http", "opaque-connector-fixture-8719"},
		{"captured Notion", "notion", "zQ9v"},
		{"file HTTP", "http", "zV7w"},
		{"file Notion", "notion", "[redacted]"},
	} {
		t.Run(test.name, func(t *testing.T) {
			const name = "EXAMPLE_VALUE"
			token := test.token
			t.Setenv(name, "")
			dir := t.TempDir()
			db, config := filepath.Join(dir, "test.db"), filepath.Join(dir, "config.json")
			connector := map[string]any{"name": "example", "kind": test.kind}
			if test.kind == "http" {
				connector["allowed_prefixes"] = []string{"https://example.com/"}
				connector["token_envs"] = []string{name}
			} else {
				connector["databases"] = []string{"00000000000000000000000000000001"}
				connector["token_env"] = name
			}
			ws := map[string]any{"name": "default", "owners": []string{"owner"}, "members": []string{token}}
			data := map[string]any{"version": 1, "actor": "instance", "workstreams": []any{ws}, "connectors": []any{connector}}
			var deps cli.Deps
			var extraArgs []string
			if strings.HasPrefix(test.name, "file ") {
				serveSecretFile(t, name, token)
				extraArgs = []string{"--secret-file=" + name}
			} else {
				deps.Received = &secretenv.Snapshot{ConfigPresent: true, Entries: map[string]secretenv.Entry{name: {Set: true, Value: token}}}
			}
			writeConfig := func() {
				body, err := json.Marshal(data)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(config, body, 0600); err != nil {
					t.Fatal(err)
				}
				if deps.Received != nil {
					deps.Received.Config = body
				}
			}
			writeConfig()
			var out bytes.Buffer
			args := append([]string{"serve", "--config", config, "--addr", "127.0.0.1:0", "--db", db}, extraArgs...)
			if code := cli.RunWithDeps(t.Context(), args, &out, &out, deps); code != 2 ||
				!strings.Contains(out.String(), "members: invalid member identity") || strings.Contains(out.String(), token) {
				t.Fatal("file member did not fail with a safe diagnostic")
			}
			if _, err := os.Stat(db); !os.IsNotExist(err) {
				t.Fatal("opened the store before member validation", err)
			}
			delete(ws, "members")
			writeConfig()
			client, log, stop := startStoredLoopService(t, db, config, data, deps, extraArgs...)
			const base = "/v1/workstreams/default/members"
			for _, action := range []string{"add", "remove"} {
				for _, actor := range []string{token, "ghp_" + strings.Repeat("a", 32), "mrt_R1_" + strings.Repeat("b", 43)} {
					var result flow.Result
					var status *api.StatusError
					err := client.Post(t.Context(), base+"/"+action, "", api.OwnerRequest{Actor: actor}, &result)
					if !errors.As(err, &status) || status.Code != http.StatusBadRequest || strings.Contains(err.Error(), actor) || len(result.Events)+len(result.Notes) != 0 {
						t.Fatalf("%s did not reject a credential safely", action)
					}
				}
			}
			for _, path := range []string{base, "/v1/workstreams", "/v1/board", "/v1/events"} {
				var view json.RawMessage
				if err := client.Get(t.Context(), path, &view); err != nil || bytes.Contains(view, []byte(token)) || bytes.Contains(view, []byte("workstream_member_")) {
					t.Fatalf("unsafe response from %s", path)
				}
			}
			stop()
			if strings.Contains(log.String(), token) {
				t.Fatal("service log contains connector credential")
			}
		})
	}
}

func scheduledManager(name, every string, cap int, script string, args ...string) map[string]any {
	return map[string]any{"name": name, "manager": map[string]any{
		"every": every, "max_failures": cap, "command": append([]string{"sh", "-ec", script, "sh"}, args...),
	}}
}

func startManagerServe(t *testing.T, db string, streams ...map[string]any) (api.Client, *runOutputBuffer) {
	t.Helper()
	return startManagerServeWith(t, db, cli.Deps{}, streams...)
}

func startManagerServeWith(t *testing.T, db string, deps cli.Deps, streams ...map[string]any) (api.Client, *runOutputBuffer) {
	t.Helper()
	config := filepath.Join(t.TempDir(), "config.json")
	data, err := json.Marshal(map[string]any{"version": 1, "actor": "pat", "workstreams": streams})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, data, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	started, done := make(chan string, 1), make(chan int, 1)
	var log runOutputBuffer
	go func() {
		done <- cli.RunWithDeps(ctx, []string{"serve", "--config", config, "--addr", "127.0.0.1:0", "--db", db, "--tick", "1h"},
			serveOutput{&log, started}, &log, deps)
	}()
	t.Cleanup(func() {
		cancel()
		if code := <-done; code != 0 {
			t.Error(code, log.String())
		}
	})
	select {
	case address := <-started:
		return api.Client{BaseURL: address, Actor: "pat"}, &log
	case <-ctx.Done():
		t.Fatal("service did not start:", log.String())
		return api.Client{}, nil
	}
}

func waitManagerState(t *testing.T, client api.Client, ws, state string) api.Board {
	t.Helper()
	var board api.Board
	waitFor(t, func() bool {
		board = api.Board{}
		return client.Get(t.Context(), "/v1/board?workstream="+ws, &board) == nil &&
			len(board.Loops) == 1 && board.Loops[0].State == state
	})
	loop := board.Loops[0]
	if loop.Kind != "manager" || loop.Name != "manager "+ws || loop.Workstream != ws {
		t.Fatalf("unexpected loop: %+v", loop)
	}
	return board
}

func TestServeConfigManagers(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	db := filepath.Join(dir, "tracker.db")
	func() {
		st, err := store.OpenSQLite(t.Context(), db)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		eng, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), st, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := eng.CreateWorkstream(t.Context(), "pat", "", "example", flow.PartialLimits{}); err != nil {
			t.Fatal(err)
		}
		if _, err := eng.SyncBacklog(t.Context(), "pat", "", "example", []flow.BacklogItem{{Ref: "ACME-1", Title: "One", Owner: "pat"}}); err != nil {
			t.Fatal(err)
		}
	}()
	example := scheduledManager("example", "1h", 3, `
		cp "$METRONOME_CONTEXT" "$1/example.json"
		printf '%s' "$METRONOME_WORKSTREAM" > "$1/example.env"
		printf '%s' '{"summary":"example ranked 1","notes":["ranked ACME-1"]}'`, dir)
	example["repos"] = []string{"acme/app"}
	team := scheduledManager("team", "1h", 3, `
		cp "$METRONOME_CONTEXT" "$1/team.json"
		printf '%s' "$METRONOME_WORKSTREAM" > "$1/team.env"
		printf '%s' '{"summary":"team labelled 0"}'`, dir)
	team["repos"] = []string{"acme/api"}
	client, log := startManagerServe(t, db, example, team)
	for _, tt := range []struct {
		ws, repo, summary string
		items             int
	}{{"example", "acme/app", "example ranked 1", 1}, {"team", "acme/api", "team labelled 0", 0}} {
		board := waitManagerState(t, client, tt.ws, "healthy")
		if board.Loops[0].Summary != tt.summary {
			t.Fatal(board.Loops[0])
		}
		env, err := os.ReadFile(filepath.Join(dir, tt.ws+".env"))
		if err != nil || string(env) != tt.ws {
			t.Fatalf("workstream env: %q, %v", env, err)
		}
		data, err := os.ReadFile(filepath.Join(dir, tt.ws+".json"))
		if err != nil {
			t.Fatal(err)
		}
		var snapshot struct {
			Workstream string
			Repos      []string
			Items      []flow.Item
		}
		if err := json.Unmarshal(data, &snapshot); err != nil {
			t.Fatal(err)
		}
		if snapshot.Workstream != tt.ws || !slices.Equal(snapshot.Repos, []string{tt.repo}) ||
			len(board.Items) != tt.items || !reflect.DeepEqual(snapshot.Items, board.Items) {
			t.Fatalf("%s context: %+v, board items: %+v", tt.ws, snapshot, board.Items)
		}
	}
	if !strings.Contains(log.String(), "manager example: note: ranked ACME-1") ||
		strings.Contains(log.String(), "example ranked 1") {
		t.Fatal(log.String())
	}
}

func TestServeConfigManagerOutput(t *testing.T) {
	token := "ghs_" + strings.Repeat("x", 24)
	appFixture(t)
	client, log := startManagerServe(t, ":memory:",
		scheduledManager("example", "1h", 3, `printf '{"summary":"token %s"}' "$1"`, token),
		scheduledManager("team", "1h", 3, `printf '%s' 'not json'`),
		scheduledManager("extra", "1h", 3, `printf '%s' '{"summary":"x","extra":1}'`),
		scheduledManager("app", "1h", 3, `printf '{"summary":"%s"}' "$GH_TOKEN"`),
	)
	for _, tt := range []struct{ ws, state, summary, failure string }{
		{"example", "healthy", "token [redacted]", ""},
		{"team", "failing", "", "command output is not a manager report"},
		{"extra", "failing", "", `unknown field "extra"`},
		{"app", "failing", "", "command output contains the GitHub App token"},
	} {
		board := waitManagerState(t, client, tt.ws, tt.state)
		loop := board.Loops[0]
		if loop.Summary != tt.summary || !strings.Contains(loop.LastError, tt.failure) {
			t.Fatal(loop)
		}
		data, err := json.Marshal(board)
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{token, "app-fixture", "app-read-fixture"} {
			if bytes.Contains(data, []byte(secret)) || strings.Contains(log.String(), secret) {
				t.Fatal("manager leaked a token")
			}
		}
	}
}

func TestServeConfigManagerSummaryDisplay(t *testing.T) {
	t.Parallel()
	token := "ghs_" + strings.Repeat("x", 24)
	text := strings.Repeat("é", 320)
	report, err := json.Marshal(map[string]any{
		"summary": token + "\u2028" + text,
		"notes":   []string{token + "\u2029note"},
	})
	if err != nil {
		t.Fatal(err)
	}
	client, log := startManagerServe(t, ":memory:",
		scheduledManager("example", "1h", 3, `printf '%s' "$1"`, string(report)))
	summary := waitManagerState(t, client, "example", "healthy").Loops[0].Summary
	if n := utf8.RuneCountInString(summary); n != 300 {
		t.Errorf("summary has %d characters, want 300 including the truncation marker", n)
	}
	if !strings.HasPrefix(summary, "[redacted] é") || !strings.HasSuffix(summary, "…") || strings.ContainsAny(summary, "\u2028\u2029") {
		t.Errorf("summary must be redacted, single-line and marked as truncated: %q", summary)
	}
	if logs := log.String(); !strings.Contains(logs, "note: [redacted] note\n") || strings.Contains(logs, token) {
		t.Errorf("expected a redacted single-line note: %q", logs)
	}
}

func TestServeConfigManagerFailureCap(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stoppedCount, resetCount := filepath.Join(dir, "stopped"), filepath.Join(dir, "reset")
	client, _ := startManagerServe(t, ":memory:",
		scheduledManager("example", "20ms", 2, `echo run >> "$1"; exit 1`, stoppedCount),
		scheduledManager("team", "20ms", 3, `
			echo run >> "$1"
			count=$(wc -l < "$1")
			test "$((count % 3))" -eq 0`, resetCount),
	)
	stopped := waitManagerState(t, client, "example", "stopped").Loops[0]
	if stopped.Failures != 2 || stopped.Running || !stopped.NextRunAt.IsZero() ||
		!strings.Contains(stopped.LastError, "stopped after 2 consecutive failed rounds") {
		t.Fatal(stopped)
	}
	var board api.Board
	waitFor(t, func() bool {
		count, err := os.ReadFile(resetCount)
		return err == nil && bytes.Count(count, []byte("\n")) >= 7 &&
			client.Get(t.Context(), "/v1/board?workstream=team", &board) == nil && len(board.Loops) == 1 &&
			board.Loops[0].LastSuccessAt.After(stopped.StoppedAt.Add(100*time.Millisecond))
	})
	if loop := board.Loops[0]; loop.State == "stopped" || loop.Failures > 2 {
		t.Fatal(loop)
	}
	if count, err := os.ReadFile(stoppedCount); err != nil || string(count) != "run\nrun\n" {
		t.Fatalf("stopped manager ran again: %q, %v", count, err)
	}
}

func TestServeConfigManagerRetriesOnSchedule(t *testing.T) {
	t.Parallel()
	countFile := filepath.Join(t.TempDir(), "runs")
	var mu sync.Mutex
	var delays []time.Duration
	deps := cli.Deps{Wait: func(ctx context.Context, delay time.Duration) error {
		mu.Lock()
		delays = append(delays, delay)
		mu.Unlock()
		return ctx.Err()
	}}
	client, log := startManagerServeWith(t, ":memory:", deps,
		scheduledManager("example", "1h", 3, `echo run >> "$1"; exit 1`, countFile))
	stopped := waitManagerState(t, client, "example", "stopped").Loops[0]
	if stopped.Failures != 3 || !strings.Contains(stopped.LastError, "stopped after 3 consecutive failed rounds") {
		t.Fatal(stopped)
	}
	waitFor(t, func() bool {
		return strings.Contains(log.String(), "manager example: round 3 failed")
	})
	if logs := log.String(); strings.Count(logs, "retrying in") != 2 ||
		!strings.Contains(logs, "command exited 1; stopped\n") {
		t.Fatal(logs)
	}
	mu.Lock()
	got := slices.Clone(delays)
	mu.Unlock()
	if len(got) != 2 || got[0] <= 59*time.Minute || got[0] > time.Hour ||
		got[1] <= 59*time.Minute || got[1] > time.Hour {
		t.Fatalf("waits = %v, want two waits of about an hour", got)
	}
	if count, err := os.ReadFile(countFile); err != nil || string(count) != "run\nrun\nrun\n" {
		t.Fatalf("runs = %q, want exactly three: %v", count, err)
	}
}

func TestServeInvalidConfig(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	config, db := filepath.Join(dir, "config.json"), filepath.Join(dir, "metronome.db")
	if err := os.WriteFile(config, []byte(`{"version":2}`), 0600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if code := cli.Run(t.Context(), []string{"serve", "--config", config, "--db", db}, &out, &errOut); code != 2 || !strings.Contains(errOut.String(), "version") {
		t.Fatal(code, errOut.String())
	}
	if _, err := os.Stat(db); !os.IsNotExist(err) {
		t.Fatalf("database must not exist: %v", err)
	}
}

func TestServeInvalidManagerField(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	config, db := filepath.Join(dir, "config.json"), filepath.Join(dir, "metronome.db")
	data := `{"version":1,"actor":"pat","workstreams":[{"name":"team"},{"manager":{"every":"1h","command":["true"],"extra":1},"name":"example"}]}`
	if err := os.WriteFile(config, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if code := cli.Run(t.Context(), []string{"serve", "--config", config, "--db", db, "--addr", "127.0.0.1:0"}, &out, &errOut); code != 2 ||
		!strings.Contains(errOut.String(), "workstream example manager:") || !strings.Contains(errOut.String(), `unknown field "extra"`) {
		t.Errorf("serve: %d: %s", code, errOut.String())
	}
	if _, err := os.Stat(db); !os.IsNotExist(err) || out.Len() != 0 {
		t.Fatalf("invalid manager must be rejected before opening the database or serving: %v, %q", err, out.String())
	}
}

func TestServeInvalidBranding(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	config, db := filepath.Join(dir, "config.json"), filepath.Join(dir, "metronome.db")
	if err := os.WriteFile(config, []byte(`{"version":1,"actor":"pat","branding":{"logo":"missing.svg"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if code := cli.Run(t.Context(), []string{"serve", "--config", config, "--db", db, "--addr", "invalid"}, &out, &errOut); code != 2 ||
		!strings.Contains(errOut.String(), `branding logo "missing.svg"`) {
		t.Fatalf("serve: %d: %s", code, errOut.String())
	}
	if _, err := os.Stat(db); !os.IsNotExist(err) || out.Len() != 0 {
		t.Fatalf("invalid branding must be rejected before opening the database or serving: %v, %q", err, out.String())
	}
}

func TestServeInvalidUTF8ReplyFooter(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	config, db := filepath.Join(dir, "config.json"), filepath.Join(dir, "metronome.db")
	data := `{"version":1,"actor":"pat","workstreams":[{"name":"team"},{"name":"example","review":{"reply_footer":"invalid` + "\xff" + `"}}]}`
	if err := os.WriteFile(config, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if code := cli.Run(t.Context(), []string{"serve", "--config", config, "--db", db, "--addr", "invalid"}, &out, &errOut); code != 2 || !strings.Contains(errOut.String(), "footer") {
		t.Errorf("expected invalid footer, got %d: %s", code, errOut.String())
	}
	if _, err := os.Stat(db); !os.IsNotExist(err) {
		t.Fatalf("invalid config must be rejected before opening the database: %v", err)
	}
}

func TestServeConfigApplyFailure(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	config, db := filepath.Join(dir, "config.json"), filepath.Join(dir, "metronome.db")
	st, err := store.OpenSQLite(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	eng, err := flow.NewEngine(t.Context(), operatedConfig(), st, nil)
	if err != nil {
		st.Close()
		t.Fatal(err)
	}
	_, err = eng.SetAdoptLabel(t.Context(), "operator", "", "default", "adopt")
	st.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, []byte(`{"version":1,"actor":"pat","workstreams":[{"name":"example","adopt_label":"adopt","intake":{"every":"1ms","command":["echo","{\"items\":[]}"]}}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if code := cli.Run(ctx, []string{"serve", "--config", config, "--db", db, "--addr", "127.0.0.1:0"}, &out, &errOut); code != 1 || !strings.Contains(errOut.String(), "already used") || strings.Contains(out.String()+errOut.String(), "round 1") {
		t.Fatal(code, out.String(), errOut.String())
	}
}

func TestServeConfigSettingsDoNotGrantTheInstanceActor(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	db, config := filepath.Join(dir, "test.db"), filepath.Join(dir, "config.json")
	ws := map[string]any{"name": "default", "run_as": "svc-example", "adopt_label": "adopt", "repos": []string{"acme/app"},
		"limits": map[string]any{"execute": 2}, "merge": map[string]any{"on_behind": "ignore"},
		"release": map[string]any{"claim_tiers": "all"}, "review": map[string]any{"quiet_period": "2m"}}
	data := map[string]any{"version": 1, "actor": "pat", "workstreams": []any{ws}}
	client, _, _ := startStoredLoopService(t, db, config, data, cli.Deps{})
	ctx := t.Context()
	var views []flow.WorkstreamView
	if err := client.Get(ctx, "/v1/workstreams", &views); err != nil || len(views) != 1 {
		t.Fatal(views, err)
	}
	view := views[0]
	if len(view.Owners) != 0 || view.RunAs != "svc-example" || view.AdoptLabel != "adopt" || !slices.Equal(view.Repos, []string{"acme/app"}) ||
		view.Limits.Execute != 2 || view.Merge.OnBehind != "ignore" || view.Release.ClaimTiers != "all" || view.Review.QuietSeconds != 120 {
		t.Fatalf("instance configuration was not applied: %+v", view)
	}
	client.Actor = "pat"
	quiet := 300
	err := client.Post(ctx, "/v1/workstreams/default/review", "", flow.PartialReviewSettings{QuietSeconds: &quiet}, nil)
	var status *api.StatusError
	if !errors.As(err, &status) || status.Code != http.StatusForbidden {
		t.Fatalf("instance actor changed settings over HTTP: %v", err)
	}
}

func TestServeMergeOrderingRequiresConfiguredOperator(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	db, config := filepath.Join(dir, "test.db"), filepath.Join(dir, "config.json")
	writeServeConfig(t, config, `{"version":1,"actor":"operator"}`)
	client, _, stop := startConfiguredService(t, db, config)
	e := &env{t: t, dir: dir, url: client.BaseURL}
	args := []string{"workstream", "set", "default", "--land-older-first", "on", "--hold-timeout", "90m"}
	if output, code := e.run("operator", args...); code == 0 || !strings.Contains(output, "owner or operator") {
		t.Fatalf("unconfigured actor changed merge settings: exit=%d output=%s", code, output)
	}
	check := func(enabled bool, timeout string) {
		t.Helper()
		var board api.Board
		if err := client.Get(t.Context(), "/v1/board", &board); err != nil {
			t.Fatal(err)
		}
		if len(board.Workstreams) != 1 || board.Workstreams[0].Merge.LandOlderFirst != enabled || board.Workstreams[0].Merge.HoldTimeout != timeout {
			t.Fatalf("unexpected board merge settings: %+v", board.Workstreams)
		}
		text := e.ok("operator", "board", "--json")
		var cliBoard api.Board
		if err := json.Unmarshal([]byte(text), &cliBoard); err != nil || len(cliBoard.Workstreams) != 1 || !reflect.DeepEqual(cliBoard.Workstreams[0].Merge, board.Workstreams[0].Merge) {
			t.Fatalf("CLI board differs from API: %s, %v", text, err)
		}
	}
	check(false, "4h0m0s")
	stop()
	writeServeConfig(t, config, `{"version":1,"actor":"operator","operators":["operator"]}`)
	client, _, stop = startConfiguredService(t, db, config)
	e.url = client.BaseURL
	e.ok("operator", args...)
	check(true, "1h30m0s")
	stop()
	client, _, stop = startConfiguredService(t, db, config)
	e.url = client.BaseURL
	check(true, "1h30m0s")
	stop()
}
