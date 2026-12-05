package cli

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store/pgtest"
)

func TestServeRegistersStoredLoopsBeforeReady(t *testing.T) {
	for _, mode := range []string{"sqlite", "postgres", "standby"} {
		t.Run(mode, func(t *testing.T) {
			cleanStartupEnv(t)
			db := filepath.Join(t.TempDir(), "events.db")
			if mode != "sqlite" {
				db = pgtest.URL(t)
			}
			t.Setenv("METRONOME_TEST_DB", db)
			config := startupConfig(t, `{"version":1,"actor":"owner","operators":["owner"],
				"commands":[{"name":"feed","kind":"intake","command":["printf","{\"items\":[]}"]}],
				"workstreams":[{"name":"default","owners":["owner"]}]}`)
			oldSeed := serveSeedOwners
			serveSeedOwners = func(eng *flow.Engine, ctx context.Context, actor string, seeds map[string][]string) (flow.Result, error) {
				result, err := oldSeed(eng, ctx, actor, seeds)
				for _, name := range []string{"alpha", "beta"} {
					if err == nil {
						_, err = eng.AddSource(ctx, actor, "", "default", flow.SourceSpec{Name: name, Command: "feed", Every: "1h"})
					}
				}
				return result, err
			}
			t.Cleanup(func() { serveSeedOwners = oldSeed })
			entered, resume := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(resume) })
			// Reconciliation sorts source names. Pause its first registration log
			// before beta is registered, without adding a production test hook.
			output := remoteTestWriter(func(data []byte) (int, error) {
				if string(data) == "stored source default/alpha started\n" {
					close(entered)
					<-resume
				}
				return len(data), nil
			})
			address := cliPostgresListener(t)
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan int, 1)
			args := []string{"serve", "--db-env", "METRONOME_TEST_DB", "--config", config, "--addr", "127.0.0.1:0", "--tick", "1h"}
			if mode == "standby" {
				args = append(args, "--standby")
			}
			go func() { done <- RunWithDeps(ctx, args, output, io.Discard, Deps{}) }()
			t.Cleanup(func() {
				unblock()
				cancel()
				if code := awaitCLIValue(t, done); code != 0 {
					t.Errorf("serve exited %d", code)
				}
			})
			base := awaitCLIValue(t, address)
			awaitCLIValue(t, entered)
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/readyz", nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			wantCode, wantState := http.StatusServiceUnavailable, "starting"
			if mode == "standby" {
				wantCode, wantState = http.StatusOK, "taking_over"
			}
			if err != nil || resp.StatusCode != wantCode || !strings.Contains(string(body), `"status":"`+wantState+`"`) {
				t.Fatalf("readiness before stored registration completed: %d %s (%v)", resp.StatusCode, body, err)
			}
			unblock()
			cliPostgresState(t, base, "ready")
			var board api.Board
			client := api.Client{BaseURL: base, Actor: "owner"}
			if err := client.Get(t.Context(), "/v1/board", &board); err != nil {
				t.Fatal(err)
			}
			for _, target := range []string{"alpha", "beta"} {
				found := false
				for _, loop := range board.Loops {
					found = found || (loop.Origin == "stored" && loop.Target == target)
				}
				if !found {
					data, _ := json.Marshal(board.Loops)
					t.Fatalf("ready board missing stored source %s: %s", target, data)
				}
			}
		})
	}
}
