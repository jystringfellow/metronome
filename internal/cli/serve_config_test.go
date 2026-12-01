package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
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
	var log runOutputBuffer
	go func() {
		done <- cli.Run(ctx, []string{"serve", "--addr", "127.0.0.1:0", "--db", filepath.Join(dir, "metronome.db")}, serveOutput{&log, started}, &log)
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
	e := newReleaseServiceEnv(t)
	client := api.Client{BaseURL: e.url}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var readiness struct{ Status string }
	if err := client.Get(ctx, "/readyz", &readiness); err != nil || readiness.Status != "ready" {
		t.Fatalf("release fixture returned before service was ready: %+v, %v", readiness, err)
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
	writeConfig := func(text string) {
		t.Helper()
		if err := os.WriteFile(config, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	noCredentials := `test "${METRONOME_TOKEN-unset}:${METRONOME_RUN_TOKEN-unset}:${METRONOME_CREDENTIALS-}" = unset:unset:none; `
	command := []string{"sh", "-ec", noCredentials + `if [ ! -f "$1" ]; then touch "$1"; exit 1; fi; test "$METRONOME_TEST_SECRET" = s3cret; printf '%s\n' '{"items":[{"ref":"ACME-1","title":"first","owner":"pat"}]}'`, "sh", counter}
	intake, _ := json.Marshal(command)
	publish, _ := json.Marshal([]string{"sh", "-ec", noCredentials + `cat >> "$1"`, "sh", published})
	writeConfig(fmt.Sprintf(`{"version":1,"actor":"pat","branding":{"logo":"logo.svg"},"workstreams":[{"name":"example","run_as":"svc-example","review":{"changes_requested":false,"quiet_period":"2m","trust":["pat","sam"]},"merge":{"on_behind":"ignore"},"limits":{"execute":2},"intake":{"every":"10ms","command":%s},"publish":[{"name":"board","every":"10ms","command":%s}]}],"github_poll":{"every":"10ms"}}`, intake, publish))
	start := func(check func(context.Context, *api.Client)) (string, string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		var out, errOut bytes.Buffer
		started := make(chan string, 1)
		done := make(chan int, 1)
		go func() {
			done <- cli.RunWithDeps(ctx, []string{"--as", "pat", "serve", "--addr", "127.0.0.1:0", "--db", db, "--config", config, "--tick", "1h"}, serveOutput{&out, started}, &errOut, cli.Deps{GitHub: branchPRs{}})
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
		if !slices.Equal(types, []string{flow.EvWorkstreamCreated, flow.EvWorkstreamCreated, flow.EvItemAdded, flow.EvItemAdded}) {
			t.Fatal(types)
		}
	}
	now := time.Now().UTC()
	start(now, "added 2 items")
	start(now.Add(time.Minute), "found nothing new")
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
		for _, secret := range []string{token, "app-fixture"} {
			if bytes.Contains(data, []byte(secret)) || strings.Contains(log.String(), secret) {
				t.Fatal("manager leaked a token")
			}
		}
	}
}

func TestServeConfigManagerSummaryDisplay(t *testing.T) {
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
	dir := t.TempDir()
	config, db := filepath.Join(dir, "config.json"), filepath.Join(dir, "metronome.db")
	st, err := store.OpenSQLite(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	eng, err := flow.NewEngine(t.Context(), flow.DefaultConfig(), st, nil)
	if err != nil {
		st.Close()
		t.Fatal(err)
	}
	_, err = eng.SetAdoptLabel(t.Context(), "pat", "", "default", "adopt")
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
