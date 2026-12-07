package github_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestPollArchiveReimportWaiters(t *testing.T) {
	for _, mode := range []string{"current-id", "missing-id", "legacy-ref"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			storage := store.NewMemory()
			cfg := operatedConfig()
			eng, err := flow.NewEngine(ctx, cfg, storage, nil)
			if err != nil {
				t.Fatal(err)
			}
			ok := func(r flow.Result, err error) { t.Helper(); must(t, r, err) }
			ok(eng.CreateWorkstream(ctx, "operator", "", "example", flow.PartialLimits{}))
			a := flow.Adoption{Workstream: "example", Repo: "acme/app", HeadRepo: "acme/app", Number: 1, Branch: "old", HeadSHA: "old-head", Author: "pat", Title: "Old identity", Tier: new(0)}
			ok(eng.AdoptPR(ctx, "github", "", a))
			ok(eng.ChecksCompleted(ctx, "github", "", "I1.1", "old-head", true))
			ok(eng.ReadyForReview(ctx, "github", "", "I1.1"))
			ok(eng.PRApproved(ctx, "github", "", "I1.1", "old-head", "rev"))
			ok(eng.PRMerged(ctx, "github", "", "I1.1", "rev"))
			ok(eng.ArchiveWorkstream(ctx, "operator", "", "example"))
			ok(eng.UnarchiveWorkstream(ctx, "operator", "", "example"))
			ok(eng.SyncBacklog(ctx, "pat", "", "example", []flow.BacklogItem{{Ref: "acme/app#1", Title: "New owner", Owner: "pat"}, {Ref: "dependent", Title: "Dependent", Owner: "pat", After: []string{"acme/app#1"}}}))
			for _, id := range []string{"I2", "I3"} {
				ok(eng.StartPlan(ctx, "pat", "", "example", id))
				ok(eng.ProposePlan(ctx, "planner", "", id, []flow.SliceSpec{{Title: id, Repo: "acme/app"}}, "pat"))
				ok(eng.ApprovePlan(ctx, "pat", "", id, nil))
			}
			res, err := eng.Claim(ctx, "pat", "", "runner", "example", "I2.1")
			must(t, res, err)
			claim, _ := flow.ClaimFrom(res)
			ok(eng.Submit(ctx, "pat", "", claim.RunID, "new-owner"))
			ok(eng.PROpened(ctx, "github", "", "I2.1", "acme/app", 2, "new-head"))
			eng, err = flow.NewEngine(ctx, cfg, storage, nil)
			if err != nil {
				t.Fatal(err)
			}
			handler := api.Handler(eng)
			client := &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/board" {
					handler.ServeHTTP(w, r)
					return
				}
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, r)
				var board api.Board
				if err := json.Unmarshal(rec.Body.Bytes(), &board); err != nil {
					t.Fatal(err)
				}
				if mode != "legacy-ref" {
					slices.Reverse(board.Items)
				}
				for i := range board.Slices {
					if board.Slices[i].ID == "I3.1" {
						switch mode {
						case "missing-id":
							board.Slices[i].ItemDependencies[0].ItemID = "missing"
						case "legacy-ref":
							board.Slices[i].ItemDependencies = nil
						}
					}
				}
				if err := json.NewEncoder(w).Encode(board); err != nil {
					t.Fatal(err)
				}
			})}}}
			p := github.Poller{Client: client, Source: fakeGitHub{"acme/app new-owner": {Repo: "acme/app", Number: 2, HeadSHA: "new-head", State: github.PRClosed}}}
			result, err := p.Once(ctx)
			if err != nil || len(result.Errors) > 0 {
				t.Fatal(result, err)
			}
			notes := strings.Join(result.Notes, "\n")
			expected := "I3.1 cannot be claimed: it waits on item acme/app#1, whose slice I2.1"
			if strings.Contains(notes, expected) != (mode != "missing-id") {
				t.Fatalf("%s: %s", mode, notes)
			}
			if strings.Contains(notes, "whose slice I1.1") {
				t.Fatal("historical dependency used", notes)
			}
		})
	}
}
