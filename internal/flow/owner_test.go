package flow_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestStoredIntakeChangesOwnerOnlyForItsSource(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) {
		cfg.Loops = loopTestPolicy{}
		cfg.IntakeActors = []string{"source-bot"}
	})
	h.workstream("example", flow.PartialLimits{})
	h.ok(h.eng.AddSource(ctx(), "pat", "", "example", flow.SourceSpec{Name: "alpha", Command: "backlog"}))
	items := sourceItems(1)
	intake := func(source string) flow.Result {
		t.Helper()
		return h.ok(h.eng.IntakeSource(ctx(), "source-bot", "", "example", source, items))
	}
	wantEventTypes(t, intake("alpha"), flow.EvItemAdded)
	claim, ok := flow.PlanClaimFrom(h.ok(h.eng.ClaimPlan(ctx(), "planner", "", "laptop", "example", "I1")))
	if !ok {
		t.Fatal("no planning claim")
	}
	h.ok(h.eng.ProposePlanForRun(ctx(), "planner", "", claim.RunID, "I1", []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}))
	h.ok(h.eng.RaiseFlag(ctx(), "planner", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Which format?", ""))

	items[0].Owner = "lee"
	wantEventTypes(t, intake("alpha"), flow.EvItemOwnerChanged)
	items[0].Owner = "sam"
	legacy := intake("")
	wantEventTypes(t, legacy)
	wantNote(t, legacy, "ACME-1 belongs to source alpha")

	for _, eng := range []*flow.Engine{h.eng, h.reload()} {
		eng.View(func(s *flow.State) {
			item := s.ItemView("I1")
			if item.Source != "alpha" || item.PreviousOwner != "pat" || item.Owner != "lee" || item.SourceOwner != "lee" || item.Approver != "lee" {
				t.Fatalf("item after intake: %+v", item)
			}
			if len(s.Inbox("lee")) != 2 || len(s.Inbox("pat")) != 0 || len(s.Inbox("sam")) != 0 {
				t.Fatal("expected both open asks to move only to lee")
			}
		})
	}
}

func TestIntakeChangesOwnerAndMovesAsks(t *testing.T) {
	h := newHarness(t, func(c *flow.Config) { c.IntakeActors = []string{"pat"} })
	items := sourceItems(1)
	h.intake(items...)
	subject := flow.Subject{Kind: flow.SubjectItem, ID: "I1"}
	h.ok(h.eng.RaiseFlag(ctx(), "planner", "", subject, flow.AskAnswer, "Already answered?", ""))
	h.ok(h.eng.ResolveFlag(ctx(), "pat", "", "F1", "Yes"))
	claim, ok := flow.PlanClaimFrom(h.ok(h.eng.ClaimPlan(ctx(), "planner", "", "laptop", "", "I1")))
	if !ok {
		t.Fatal("no planning claim")
	}
	h.ok(h.eng.ProposePlanForRun(ctx(), "planner", "", claim.RunID, "I1", []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}))
	h.ok(h.eng.RaiseFlag(ctx(), "planner", "", subject, flow.AskAnswer, "Which format?", ""))
	h.ok(h.eng.RaiseFlag(ctx(), "planner", "", subject, flow.AskAnswer, "Which locale?", "sam"))
	read := func(eng *flow.Engine) (flow.Item, map[string]*flow.Flag) {
		var item flow.Item
		flags := map[string]*flow.Flag{}
		eng.View(func(s *flow.State) {
			item = s.ItemView("I1")
			for id, f := range s.Flags {
				copy := *f
				flags[id] = &copy
			}
		})
		return item, flags
	}
	legacyItem, legacyFlags := read(h.eng)
	if replayed, flags := read(h.reload()); !reflect.DeepEqual(replayed, legacyItem) || !reflect.DeepEqual(flags, legacyFlags) ||
		replayed.SourceOwner != "pat" || replayed.PreviousOwner != "" {
		t.Fatalf("legacy replay: %+v, %v", replayed, flags)
	}
	before := h.eng.LastSeq()
	items[0].Owner = "lee"
	result := h.intake(items...)
	wantEventTypes(t, result, flow.EvItemOwnerChanged)
	wantNote(t, result, "the source changed owner from pat to lee")
	var got, want any
	if err := json.Unmarshal(result.Events[0].Data, &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(`{"item_id":"I1","owner":"lee","previous":"pat","source":true,"approver":true,"flags":["F2","F3"]}`), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("event data: %s", result.Events[0].Data)
	}
	item, flags := read(h.eng)
	if item.Owner != "lee" || item.Approver != "lee" || item.PreviousOwner != "pat" || item.SourceOwner != "lee" {
		t.Fatalf("item: %+v", item)
	}
	for _, id := range []string{"F2", "F3"} {
		legacyFlags[id].Owner = "lee"
	}
	if !reflect.DeepEqual(flags, legacyFlags) {
		t.Fatalf("asks did not move without changing their clocks: %+v", flags)
	}
	h.eng.View(func(s *flow.State) {
		if len(s.Inbox("pat")) != 0 || len(s.Inbox("lee")) != 2 || len(s.Inbox("sam")) != 1 {
			t.Fatal("unexpected inboxes after owner change")
		}
	})
	if transitions, _ := h.eng.Transitions("default", before, 100); len(transitions) != 0 {
		t.Fatalf("owner change emitted publisher transitions: %v", transitions)
	}
	wantEventTypes(t, h.intake(items...))
	h.eng = h.reload()
	if replayed, asks := read(h.eng); !reflect.DeepEqual(replayed, item) || !reflect.DeepEqual(asks, flags) {
		t.Fatalf("owner change replay: %+v, %v", replayed, asks)
	}
	_, err := h.eng.ApprovePlan(ctx(), "pat", "", "I1", nil)
	wantCode(t, err, flow.CodeConflict)
	h.ok(h.eng.ApprovePlan(ctx(), "lee", "", "I1", nil))
}

func TestIntakeOwnerChangeKeepsClaims(t *testing.T) {
	h := newHarness(t, func(c *flow.Config) { c.IntakeActors = []string{"pat"} })
	items := sourceItems(1, 2)
	h.intake(items...)
	h.approvedItem("I1", 2)
	h.ok(h.eng.Assign(ctx(), "pat", "", "I1", "laptop"))
	execute := h.claim("laptop")
	plan, ok := flow.PlanClaimFrom(h.ok(h.eng.ClaimPlan(ctx(), "planner", "", "laptop", "", "I2")))
	if !ok {
		t.Fatal("no planning claim")
	}
	h.ok(h.eng.RaiseFlag(ctx(), "planner", "", flow.Subject{Kind: flow.SubjectSlice, ID: "I1.2"}, flow.AskAnswer, "Which format?", ""))
	h.ok(h.eng.RaiseFlag(ctx(), "planner", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Who tests it?", "rev"))
	read := func() (flow.Run, flow.Run, flow.StageUsage) {
		var executeRun, planRun flow.Run
		var usage flow.StageUsage
		h.eng.View(func(s *flow.State) {
			executeRun, planRun, usage = *s.Runs[execute.RunID], *s.Runs[plan.RunID], s.StageUsage("default")
		})
		return executeRun, planRun, usage
	}
	beforeExecute, beforePlan, beforeUsage := read()
	items[0].Owner, items[1].Owner = "lee", "sam"
	wantEventTypes(t, h.intake(items...), flow.EvItemOwnerChanged, flow.EvItemOwnerChanged)
	afterExecute, afterPlan, afterUsage := read()
	if !reflect.DeepEqual(beforeExecute, afterExecute) || !reflect.DeepEqual(beforePlan, afterPlan) || beforeUsage != afterUsage {
		t.Fatal("owner change affected active claims or slots")
	}
	if it := h.item("I1"); it.Assignment == nil || it.Assignment.By != "pat" || it.Assignment.Runner != "laptop" {
		t.Fatalf("assignment changed: %+v", it.Assignment)
	}
	h.eng.View(func(s *flow.State) {
		if f := s.Flags["F2"]; f == nil || f.Owner != "lee" || f.Subject.ID != "I1.2" {
			t.Fatalf("slice ask: %+v", f)
		}
		if f := s.Flags["F3"]; f == nil || f.Owner != "rev" {
			t.Fatalf("explicitly addressed ask: %+v", f)
		}
		if !reflect.DeepEqual(s.Slices["I1.2"].Approvers, []string{"rev"}) {
			t.Fatal("slice reviewers changed")
		}
	})
}

func TestInvalidIntakeDoesNotChangeOwner(t *testing.T) {
	h := newHarness(t, func(c *flow.Config) { c.IntakeActors = []string{"pat"} })
	items := sourceItems(1, 2)
	h.intake(items...)
	before := h.eng.LastSeq()
	items[0].Owner, items[1].Owner = "lee", ""
	_, err := h.eng.IntakeBacklog(ctx(), "pat", "", "default", items)
	wantCode(t, err, flow.CodeInvalid)
	if h.eng.LastSeq() != before || h.item("I1").Owner != "pat" || h.item("I2").Status != flow.ItemReady {
		t.Fatal("invalid intake applied a partial change")
	}
}

func TestIntakeOwnerChangeSkipsClosedAndOtherWorkstreams(t *testing.T) {
	h := newHarness(t, func(c *flow.Config) { c.IntakeActors = []string{"pat"} })
	items := sourceItems(1, 2, 3, 4)
	items[1].PRs = []string{"acme/app#12"}
	h.intake(items[:3]...)
	h.workstream("example", flow.PartialLimits{})
	h.ok(h.eng.IntakeBacklog(ctx(), "pat", "", "example", items[3:]))
	h.ok(h.eng.StartPlan(ctx(), "pat", "", "", "I1"))
	h.ok(h.eng.DropPlan(ctx(), "pat", "", "I1"))
	req := adoption()
	req.ItemID = "I2"
	h.ok(h.eng.AdoptPR(ctx(), "github", "", req))
	h.ok(h.eng.ChecksCompleted(ctx(), "github", "", "I2.1", "abc", true))
	h.ok(h.eng.ReadyForReview(ctx(), "github", "", "I2.1"))
	h.ok(h.eng.PRMerged(ctx(), "github", "", "I2.1", "pat"))
	items[2].ClaimedBy = "laptop"
	h.intake(items...)
	for i := range items {
		items[i].Owner = "lee"
	}
	result := h.intake(items...)
	wantEventTypes(t, result, flow.EvItemOwnerChanged)
	wantNote(t, result, "ACME-4 is in workstream example; not synced")
	for _, id := range []string{"I1", "I2", "I4"} {
		if it := h.item(id); it.Owner != "pat" {
			t.Fatalf("unexpected owner: %+v", it)
		}
	}
	for _, id := range []string{"I1", "I2"} {
		_, err := h.eng.SetOwner(ctx(), "pat", "", id, "lee")
		wantCode(t, err, flow.CodeConflict)
	}
	if it := h.item("I3"); it.Owner != "lee" || it.Status != flow.ItemShelved || it.ClaimedBy != "laptop" {
		t.Fatalf("shelved item: %+v", it)
	}
}

func TestSetOwnerPermissions(t *testing.T) {
	h := newHarness(t, func(c *flow.Config) { c.Operators = []string{"ops"} })
	h.backlog(1)
	result := h.ok(h.eng.SetOwner(ctx(), "pat", "set-owner", "I1", "sam"))
	wantEventTypes(t, result, flow.EvItemOwnerChanged)
	if event := result.Events[0]; event.Actor != "pat" || strings.Contains(string(event.Data), `"source"`) {
		t.Fatal(event)
	}
	if dup := h.ok(h.eng.SetOwner(ctx(), "pat", "set-owner", "I1", "sam")); !dup.Duplicate || !reflect.DeepEqual(result.Events, dup.Events) {
		t.Fatal(dup)
	}
	for _, actor := range []string{"pat", "lee", "Ops"} {
		_, err := h.eng.SetOwner(ctx(), actor, "", "I1", "sam")
		wantCode(t, err, flow.CodeForbidden)
	}
	for _, invalid := range []string{"", " x", "a\nb", "\xff", strings.Repeat("x", 257)} {
		_, err := h.eng.SetOwner(ctx(), "sam", "", "I1", invalid)
		wantCode(t, err, flow.CodeInvalid)
		_, err = h.eng.SetOwner(ctx(), invalid, "", "I1", "lee")
		wantCode(t, err, flow.CodeInvalid)
	}
	_, err := h.eng.SetOwner(ctx(), "ops", "", "I9", "lee")
	wantCode(t, err, flow.CodeNotFound)
	wantEventTypes(t, h.ok(h.eng.SetOwner(ctx(), "sam", "", "I1", "sam")))
	wantEventTypes(t, h.ok(h.eng.SetOwner(ctx(), "ops", "", "I1", "lee")), flow.EvItemOwnerChanged)
	h.cfg.Operators = nil
	h.eng = h.reload()
	if item := h.item("I1"); item.Owner != "lee" || item.PreviousOwner != "sam" || item.SourceOwner != "pat" {
		t.Fatalf("owner change did not replay without operators: %+v", item)
	}
}

func TestHandSetOwnerYieldsToLaterSourceChange(t *testing.T) {
	h := newHarness(t, func(c *flow.Config) { c.IntakeActors = []string{"pat"} })
	items := sourceItems(1)
	h.intake(items...)
	changed := h.ok(h.eng.SetOwner(ctx(), "pat", "", "I1", "sam"))
	wantNote(t, changed, "owner sam set in Metronome; the source still names pat")
	h.ok(h.eng.RaiseFlag(ctx(), "planner", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Which format?", ""))
	result := h.intake(items...)
	wantEventTypes(t, result)
	if len(result.Notes) != 0 {
		t.Fatal(result.Notes)
	}
	items[0].Owner = "lee"
	wantEventTypes(t, h.ok(h.eng.SyncBacklog(ctx(), "intake", "", "default", items)))
	wantEventTypes(t, h.intake(items...), flow.EvItemOwnerChanged)
	h.eng.View(func(s *flow.State) {
		if it := s.Items["I1"]; it.Owner != "lee" || it.PreviousOwner != "sam" || s.Flags["F1"].Owner != "lee" {
			t.Fatalf("source did not supersede manual change: %+v", it)
		}
	})
	h.ok(h.eng.SetOwner(ctx(), "lee", "", "I1", "sam"))
	items[0].Owner = "sam"
	result = h.intake(items...)
	wantEventTypes(t, result, flow.EvItemOwnerChanged)
	if data := string(result.Events[0].Data); !strings.Contains(data, `"previous":"sam"`) || strings.Contains(data, `"flags"`) {
		t.Fatal(data)
	}
	if it := h.item("I1"); it.SourceOwner != "sam" || it.Owner != "sam" || it.PreviousOwner != "lee" {
		t.Fatalf("source-only sync changed owner history: %+v", it)
	}
	wantEventTypes(t, h.intake(items...))
}

func TestIntakeRefusesUntrustedOwnerChange(t *testing.T) {
	h := newHarness(t, func(c *flow.Config) {
		c.IntakeActors, c.Operators = []string{"intake"}, []string{"ops"}
	})
	items := sourceItems(1)
	h.intake(items...)
	items[0].Owner, items[0].Title = "lee", "New title"
	wantEventTypes(t, h.ok(h.eng.IntakeBacklog(ctx(), "lee", "", "default", items)), flow.EvItemUpdated)
	h.ok(h.eng.StartPlan(ctx(), "planner", "", "", "I1"))
	h.ok(h.eng.ProposePlan(ctx(), "planner", "", "I1", []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}, ""))
	result := h.ok(h.eng.IntakeBacklog(ctx(), "lee", "", "default", items))
	wantNote(t, result, "only the instance's intake or an operator can change owners; kept pat")
	wantEventTypes(t, result)
	h.eng.View(func(s *flow.State) {
		if it := s.Items["I1"]; it.Owner != "pat" || it.SourceOwner != "pat" || it.Approver != "pat" ||
			it.Title != "New title" || len(s.Inbox("pat")) != 1 || len(s.Inbox("lee")) != 0 {
			t.Fatalf("refused owner update: %+v", it)
		}
	})
	wantEventTypes(t, h.ok(h.eng.IntakeBacklog(ctx(), "ops", "", "default", items)), flow.EvItemOwnerChanged)
	h.eng.View(func(s *flow.State) {
		if it := s.Items["I1"]; it.Owner != "lee" || it.SourceOwner != "lee" || it.Approver != "lee" || len(s.Inbox("lee")) != 1 {
			t.Fatalf("operator intake did not move ownership: %+v", it)
		}
	})
}

func TestIntakeIgnoresDefaultedOwner(t *testing.T) {
	h := newHarness(t, func(c *flow.Config) { c.IntakeActors = []string{"pat"} })
	items := sourceItems(1)
	items[0].OwnerDefaulted = true
	h.intake(items...)
	h.eng = h.reload()
	if it := h.item("I1"); it.Owner != "pat" || it.SourceOwner != "" {
		t.Fatalf("defaulted owner did not replay: %+v", it)
	}
	h.ok(h.eng.RaiseFlag(ctx(), "planner", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Which format?", ""))
	items[0].Owner = "sam"
	result := h.intake(items...)
	wantEventTypes(t, result)
	if it := h.item("I1"); it.Owner != "pat" || it.SourceOwner != "" || len(result.Notes) != 0 {
		t.Fatalf("fallback changed owner: %+v, %v", it, result.Notes)
	}
	items[0].Owner, items[0].OwnerDefaulted = "lee", false
	wantEventTypes(t, h.intake(items...), flow.EvItemOwnerChanged)
	items[0].Owner, items[0].OwnerDefaulted = "sam", true
	wantEventTypes(t, h.intake(items...))
	h.cfg.IntakeActors = nil
	h.eng = h.reload()
	h.eng.View(func(s *flow.State) {
		if it := s.Items["I1"]; it.Owner != "lee" || it.PreviousOwner != "pat" || it.SourceOwner != "lee" || len(s.Inbox("lee")) != 1 {
			t.Fatalf("source assignment did not move ownership: %+v", it)
		}
	})
}

func TestSourceOwnerNormalisationPreservesTransfer(t *testing.T) {
	for _, transfer := range []string{"manual", "driver"} {
		for _, report := range []string{"authorized", "unauthorized", "defaulted", "unlisted"} {
			t.Run(transfer+"/"+report, func(t *testing.T) {
				h := driverHarness(t, true, "driver", "sam@example.com")
				item := flow.BacklogItem{Ref: "ACME-1", Title: "Export", Owner: "Pat.Lee@example.com", OwnerDefaulted: false}
				h.driverIntake(item)
				if got := h.item("I1"); got.Owner != item.Owner || got.SourceOwner != item.Owner {
					t.Fatal(got)
				}
				if transfer == "manual" {
					h.ok(h.eng.SetOwner(ctx(), "operator", "", "I1", "sam@example.com"))
				}
				claimResult := h.ok(h.eng.ClaimPlan(proposalAuth("sam@example.com"), "sam@example.com", "", "runner", "", "I1"))
				claim, ok := flow.PlanClaimFrom(claimResult)
				if !ok {
					t.Fatal("no planning claim")
				}
				h.ok(h.eng.ProposePlanForRun(ctx(), "sam@example.com", "", claim.RunID, "I1", []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}))
				h.ok(h.eng.RaiseFlag(ctx(), "planner", "", proposalItem, flow.AskAnswer, "Which format?", ""))
				h.ok(h.eng.ProposeAction(proposalAuth("other@example.com"), "other@example.com", "", answerRequest("F2")))
				snapshot := func(eng *flow.Engine, source string) string {
					t.Helper()
					var raw []byte
					eng.View(func(s *flow.State) {
						it := s.ItemView("I1")
						if source != "" {
							it.SourceOwner = source
						}
						var err error
						raw, err = json.Marshal([]any{it, s.Flags, s.Runs, s.StageUsage("default"), s.AllProposals()})
						if err != nil {
							t.Fatal(err)
						}
					})
					return string(raw)
				}
				got := h.item("I1")
				if got.Owner != "sam@example.com" || got.OwnerFromSource || got.OwnerDriven != (transfer == "driver") || got.Approver != got.Owner {
					t.Fatal(got)
				}
				item.Owner = "pat.lee@example.com"
				actor, wantSource := "intake", item.Owner
				items := []flow.BacklogItem{item}
				switch report {
				case "unauthorized":
					actor, wantSource = "other", "Pat.Lee@example.com"
				case "defaulted":
					items[0].OwnerDefaulted, wantSource = true, "Pat.Lee@example.com"
				case "unlisted":
					items, wantSource = nil, "Pat.Lee@example.com"
				}
				want := snapshot(h.eng, wantSource)
				result := h.ok(h.eng.IntakeBacklog(ctx(), actor, "", "default", items))
				if report == "authorized" {
					wantEventTypes(t, result, flow.EvItemSourceOwnerNormalised)
				} else {
					wantEventTypes(t, result)
				}
				for _, eng := range []*flow.Engine{h.eng, h.reload()} {
					if actual := snapshot(eng, ""); actual != want {
						t.Fatalf("transfer changed after intake/replay:\n%s\nwant:\n%s", actual, want)
					}
				}
				wantEventTypes(t, h.ok(h.eng.IntakeBacklog(ctx(), actor, "", "default", items)))
				if report == "authorized" {
					item.Owner = "lee@example.com"
					h.driverIntake(item)
					if got := h.item("I1"); got.Owner != item.Owner || got.SourceOwner != item.Owner || !got.OwnerFromSource {
						t.Fatal(got)
					}
				}
			})
		}
	}
}

func TestSourceOwnerNormalisationRejectsStaleReplay(t *testing.T) {
	h := newHarness(t, nil)
	h.intake(flow.BacklogItem{Ref: "ACME-1", Title: "Export", Owner: "Pat.Lee@example.com"})
	h.eng.View(func(s *flow.State) {
		for _, data := range []string{
			`{"item_id":"I1","previous":"Other@example.com","owner":"other@example.com"}`,
			`{"item_id":"I1","previous":"Pat.Lee@example.com","owner":"sam@example.com"}`,
			`{"item_id":"missing","previous":"Pat.Lee@example.com","owner":"pat.lee@example.com"}`,
		} {
			err := s.Apply(flow.Event{Type: flow.EvItemSourceOwnerNormalised, Data: json.RawMessage(data)})
			if err == nil {
				t.Fatal("invalid source normalization accepted")
			}
			if s.ItemView("I1").SourceOwner != "Pat.Lee@example.com" {
				t.Fatal("invalid event changed source owner")
			}
		}
	})
}
