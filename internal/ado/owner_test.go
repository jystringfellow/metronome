package ado

import (
	"reflect"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestEmailOwnerSourceUpdate(t *testing.T) {
	for _, mode := range []string{"ready", "planning", "executing", "claimed", "unauthorized", "defaulted", "unlisted"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			cfg := flow.DefaultConfig()
			cfg.IntakeActors = []string{"intake"}
			st := store.NewMemory()
			eng, err := flow.NewEngine(ctx, cfg, st, nil)
			if err != nil {
				t.Fatal(err)
			}
			must := func(_ flow.Result, err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			seed := flow.BacklogItem{Ref: "AB#12", Title: "Export", Owner: "Pat.Lee@example.com", OwnerDefaulted: false}
			must(eng.IntakeSource(ctx, "intake", "", "default", "", []flow.BacklogItem{seed}))
			eng.View(func(s *flow.State) {
				it := s.ItemView("I1")
				if it.Status != flow.ItemReady || it.Owner != seed.Owner || it.SourceOwner != seed.Owner {
					t.Fatalf("seed: %+v", it)
				}
			})
			if mode == "planning" || mode == "executing" || mode == "claimed" {
				result, err := eng.ClaimPlan(ctx, "planner", "", "laptop", "", "I1")
				if err != nil {
					t.Fatal(err)
				}
				claim, ok := flow.PlanClaimFrom(result)
				if !ok {
					t.Fatal("missing planning claim")
				}
				if mode == "planning" || mode == "executing" {
					must(eng.ProposePlanForRun(ctx, "planner", "", claim.RunID, "I1", []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}))
				}
			}
			if mode == "executing" {
				must(eng.ApprovePlan(ctx, seed.Owner, "", "I1", nil))
			}
			if mode != "claimed" {
				must(eng.RaiseFlag(ctx, "planner", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Which format?", ""))
			}
			work, err := ParseWorkItems([]byte(`{"count":1,"value":[{"id":12,"fields":{"System.Title":"Export","System.State":"New","System.AssignedTo":{"uniqueName":"Pat.Lee@example.com"}}}]}`))
			if err != nil {
				t.Fatal(err)
			}
			backlog, err := Backlog(work, "", []string{"New"}, "", "", "pat.lee@example.com")
			if err != nil {
				t.Fatal(err)
			}
			actor, want := "intake", "pat.lee@example.com"
			switch mode {
			case "unauthorized":
				actor, want = "other", seed.Owner
			case "defaulted":
				backlog.Items[0].OwnerDefaulted, want = true, seed.Owner
			case "unlisted":
				backlog.Items, want = nil, seed.Owner
			}
			var beforeRuns map[string]*flow.Run
			eng.View(func(s *flow.State) {
				beforeRuns = map[string]*flow.Run{}
				for id, run := range s.Runs {
					copy := *run
					beforeRuns[id] = &copy
				}
			})
			result, err := eng.IntakeSource(ctx, actor, "", "default", "", backlog.Items)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "unauthorized" && !strings.Contains(strings.Join(result.Notes, " "), "owner") {
				t.Fatal("missing refusal note", result)
			}
			replayed, err := flow.NewEngine(ctx, cfg, st, nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, engine := range []*flow.Engine{eng, replayed} {
				engine.View(func(s *flow.State) {
					it := s.ItemView("I1")
					status := flow.ItemReady
					if mode == "planning" || mode == "executing" || mode == "claimed" {
						status = flow.ItemPlanning
					}
					if mode == "executing" {
						status = flow.ItemExecuting
					}
					if mode == "unlisted" {
						status = flow.ItemShelved
					}
					if it.ID != "I1" || it.Owner != want || it.SourceOwner != want || it.Status != status {
						t.Fatalf("updated: %+v", it)
					}
					if want != seed.Owner && it.PreviousOwner != seed.Owner {
						t.Fatal(it)
					}
					if mode == "planning" && it.Approver != want {
						t.Fatal(it)
					}
					if !reflect.DeepEqual(beforeRuns, s.Runs) {
						t.Fatal("runs changed")
					}
					for _, flag := range s.Flags {
						if !flag.Closed && flag.Owner != want {
							t.Fatal(flag)
						}
					}
				})
			}

			repeated, err := eng.IntakeSource(ctx, actor, "", "default", "", backlog.Items)
			if err != nil {
				t.Fatal(err)
			}
			for _, event := range repeated.Events {
				if event.Type == flow.EvItemOwnerChanged {
					t.Fatal("repeated intake changed owner again")
				}
			}
		})
	}
}
