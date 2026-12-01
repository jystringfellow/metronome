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
	"slices"
	"strings"
	"testing"
	"time"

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
		{Ref: "ACME-2", Title: "Assigned", Owner: "pat", PredictedTier: intp(1)},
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
		{"/v1/items/I2/plan/propose", api.ProposeRequest{Slices: []flow.SliceSpec{{Title: "First", Repo: "acme/app"}, {Title: "Second", Repo: "acme/app"}}}},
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
