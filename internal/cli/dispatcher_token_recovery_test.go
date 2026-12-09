package cli

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestPendingDispatcherScopedTokenRecovery(t *testing.T) {
	for _, scenario := range []string{"protected", "missing-protection", "mint-failure", "fingerprint-failure"} {
		t.Run(scenario, func(t *testing.T) {
			now := time.Now()
			clock := func() time.Time { return now }
			cfg := flow.DefaultConfig()
			cfg.Loops = tuningLoopPolicy{}
			path := filepath.Join(t.TempDir(), "state.db")
			disk, err := store.OpenSQLite(t.Context(), path)
			if err != nil {
				t.Fatal(err)
			}
			// Seed ordinary executable work, then run against a replayable store.
			seed := tuningEngine(t, 1)
			if _, err := disk.Append(t.Context(), seed.EventsAfter(0, 1000)); err != nil {
				t.Fatal(err)
			}
			engine, err := flow.NewEngine(t.Context(), cfg, disk, clock)
			if err != nil {
				t.Fatal(err)
			}
			spec := flow.DefaultDispatcherSpec()
			spec.Name, spec.Command, spec.Runner, spec.Remote = "build", "worker", "builder", true
			added, err := engine.AddDispatcher(t.Context(), "pat", "", "default", spec)
			if err != nil {
				t.Fatal(err)
			}
			ref := flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "stored", Revision: added.Events[0].Seq}
			lifetime, stop := context.WithCancel(t.Context())
			defer stop()
			ctx := flow.WithDispatcher(withServiceLifetime(lifetime), ref)
			first, _ := dispatchAppFixture(t, "")
			first.client = &api.Client{BaseURL: "http://example.com", Actor: "pat", HTTP: api.LocalHTTP(api.Handler(engine))}
			first.now = clock
			var updateErr error
			first.wait = func(context.Context, time.Duration) error {
				_, updateErr = engine.SetDispatcher(t.Context(), "pat", "set-pending", "default", "build", flow.DispatcherPatch{Runner: new("next")})
				stop()
				return context.Canceled
			}
			b, err := first.claimWork(ctx, "execute", "builder", "", "default", "", false)
			if err != nil {
				t.Fatal(err)
			}
			submits := filepath.Join(t.TempDir(), "submits")
			status := []string{"sh", "-ec", `test -n "$METRONOME_GITHUB_TOKEN"
 test -z "${METRONOME_GITHUB_TOKEN_ERROR-}"
 test -z "${METRONOME_RUN_TOKEN-}"
 test "$METRONOME_TASK" = T1
 printf safe/branch > "$METRONOME_BRANCH_FILE"
 printf succeeded`}
			payload, err := json.Marshal(remoteTask{Task: "T1", Status: status, Resumable: json.RawMessage("true")})
			if err != nil {
				t.Fatal(err)
			}
			policy := &instance.GitHubToken{Permissions: map[string]string{"actions": "read"}}
			options := runOptions{runner: "builder", stage: "execute", remote: true, every: time.Hour, poll: time.Millisecond, githubToken: policy,
				args: []string{"sh", "-ec", `printf '%s\n' "$METRONOME_RUN_ID" >> "$1"; printf '%s' "$2"`, "sh", submits, string(payload)}}
			if scenario == "missing-protection" {
				options.githubToken = nil
			}
			original := first.dispatchChild(ctx, b, options)
			if updateErr != nil || !original.leftOpen {
				t.Fatalf("could not leave pending recoverable run: %+v, %v", original, updateErr)
			}
			if err := disk.Close(); err != nil {
				t.Fatal(err)
			}
			disk, err = store.OpenSQLite(t.Context(), path)
			if err != nil {
				t.Fatal(err)
			}
			defer disk.Close()
			engine, err = flow.NewEngine(t.Context(), cfg, disk, clock)
			if err != nil {
				t.Fatal(err)
			}
			engine.View(func(s *flow.State) {
				d := s.Workstreams["default"].Dispatchers["build"]
				if d.Revision != ref.Revision || d.Pending == nil || !slices.Equal(d.Pending.AffectedRuns, []string{b.Claim.RunID}) {
					t.Fatalf("restart lost pending drain: %+v", d)
				}
			})
			records := engine.RecoverableRuns(ref, "pat", "execute", now)
			if len(records) != 1 || records[0].Task != "T1" || records[0].RunID != b.Claim.RunID {
				t.Fatalf("recovery changed task identity: %+v", records)
			}
			if scenario != "missing-protection" && (!records[0].DispatchTokensTracked || len(records[0].DispatchTokenFingerprints) != 1) {
				t.Fatalf("replay lost token protection: %+v", records)
			}
			resumedCtx := flow.WithDispatcher(t.Context(), ref)
			if _, err := engine.Claim(resumedCtx, "pat", "new-claim", "builder", "default", "I1.1"); flow.CodeOf(err) != flow.CodeConflict {
				t.Fatalf("pending did not fence new claim: %v", err)
			}
			failOwner := ""
			if scenario == "mint-failure" {
				failOwner = "acme"
			}
			fresh, mints := dispatchAppFixture(t, failOwner)
			local := api.LocalHTTP(api.Handler(engine))
			if scenario == "fingerprint-failure" {
				local = &http.Client{Transport: closeSignalTransport(func(r *http.Request) (*http.Response, error) {
					if strings.HasSuffix(r.URL.Path, "/dispatch-tokens") {
						return nil, errors.New("injected fingerprint storage failure")
					}
					return api.LocalHTTP(api.Handler(engine)).Transport.RoundTrip(r)
				})}
			}
			fresh.client = &api.Client{BaseURL: "http://example.com", Actor: "pat", HTTP: local}
			fresh.now, fresh.wait = clock, waitDelay
			options.githubToken = policy
			before := len(engine.EventsAfter(0, 1000))
			result := fresh.dispatchRun(resumedCtx, b.Claim.RunID, func(child *app) (runResult, error) { return child.resumeClaim(resumedCtx, records[0], options) })
			if scenario == "protected" {
				if result.err != nil || result.reason != flow.CloseSubmitted || mints.Load() != 1 {
					t.Fatalf("protected resume failed: %+v, mints=%d", result, mints.Load())
				}
			} else if scenario == "missing-protection" {
				if result.err == nil || result.closed || mints.Load() != 0 {
					t.Fatalf("unprotected run resumed: %+v", result)
				}
				// Failed adoption must retain the open run until expiry, never resubmit it.
				now = now.Add(2 * time.Hour)
				if _, err := engine.Tick(t.Context()); err != nil {
					t.Fatal(err)
				}
			} else if result.err == nil || result.reason != flow.CloseReleased || mints.Load() != 5 {
				t.Fatalf("token errors did not close unconfirmed: %+v, mints=%d", result, mints.Load())
			}
			raw, err := os.ReadFile(submits)
			if err != nil || string(raw) != b.Claim.RunID+"\n" {
				t.Fatalf("recovery submitted again: %q, %v", raw, err)
			}
			for _, event := range engine.EventsAfter(0, 1000)[before:] {
				if event.Type == flow.EvRunTokenIssued || event.Type == flow.EvSliceClaimed {
					t.Fatalf("recovery issued new work: %s", event.Type)
				}
			}
			check := func(s *flow.State) {
				t.Helper()
				d := s.Workstreams["default"].Dispatchers["build"]
				if d.Pending != nil || d.Revision == ref.Revision || d.Runner != "next" || len(s.Runs) != 1 || !s.Runs[b.Claim.RunID].Closed {
					t.Fatalf("drain did not promote: %+v", d)
				}
				holds := 0
				for _, flag := range s.Flags {
					if !flag.Closed && flag.UnconfirmedRemote != nil && flag.UnconfirmedRemote.RunID == b.Claim.RunID {
						holds++
					}
				}
				want := 1
				if scenario == "protected" {
					want = 0
				}
				if holds != want {
					t.Fatalf("verification holds=%d, want %d", holds, want)
				}
			}
			engine.View(check)
			replay, err := flow.NewEngine(t.Context(), cfg, disk, clock)
			if err != nil {
				t.Fatal(err)
			}
			replay.View(check)
			if scenario != "protected" {
				if _, err := replay.Claim(t.Context(), "other", "", "manual", "default", "I1.1"); flow.CodeOf(err) != flow.CodeConflict {
					t.Fatalf("verification hold allowed reclaim: %v", err)
				}
			}
			events := engine.EventsAfter(0, 1000)
			promotion := events[len(events)-1]
			if promotion.Type != flow.EvDispatcherSet || promotion.Actor != "metronome" || promotion.Auth != nil {
				t.Fatalf("promotion was not a separate system commit: %+v", promotion)
			}
		})
	}
}
