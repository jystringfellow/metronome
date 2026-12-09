package flow_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/skill"
	"github.com/jystringfellow/metronome/internal/store"
)

type deliveryStore struct {
	*store.Memory
	reads             int
	broken, failAudit bool
}

func (s *deliveryStore) VerifiedSkillArchive(ctx context.Context, digest string) ([]byte, error) {
	s.reads++
	if s.broken {
		return nil, errors.New("private diagnostic")
	}
	return s.Memory.VerifiedSkillArchive(ctx, digest)
}
func (s *deliveryStore) Append(ctx context.Context, events []flow.Event) ([]flow.Event, error) {
	for _, e := range events {
		if e.Type == flow.EvSkillFetchFailed && s.failAudit {
			return nil, errors.New("audit unavailable")
		}
	}
	return s.Memory.Append(ctx, events)
}

func TestSkillClaimVerificationAndFences(t *testing.T) {
	policy := skillPolicy("none")
	blob, err := skill.Build([]skill.Entry{{Path: "SKILL.md", Mode: 0100644, Data: []byte("reviewed")}}, skill.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	policy.Skills[0].Digest = blob.Digest
	h := newHarness(t, func(c *flow.Config) { c.Loops = loopTestPolicy{}; c.Skills = policy })
	storage := &deliveryStore{Memory: h.store, broken: true}
	reload := func() {
		h.eng, err = flow.NewEngine(ctx(), h.cfg, storage, h.clock.Now)
		if err != nil {
			t.Fatal(err)
		}
	}
	reload()
	ref := addPauseTestDispatcher(h)
	name := "review"
	changed := h.ok(h.eng.SetDispatcher(ctx(), "operator", "", "default", ref.Name, flow.DispatcherPatch{Skill: &name}))
	ref.Revision = changed.Events[0].Seq
	identity := flow.WithAuth(ctx(), "https://example.com", "runner-id")
	hosted := flow.WithLoopRevision(flow.WithDispatcher(identity, ref), "default", ref.Name, ref.Revision)
	claim := func(id string) (flow.Result, error) {
		return h.eng.ClaimPlan(hosted, "runner", id, "runner", "default", "")
	}
	before := h.eng.LastSeq()
	_, err = claim("idle")
	wantCode(t, err, flow.CodeNoWork)
	if storage.reads != 0 || h.eng.LastSeq() != before {
		t.Fatal("idle poll verified a blob or wrote audit")
	}
	h.backlog(1)
	storage.failAudit = true
	_, err = claim("selected")
	if err == nil || h.eng.LastSeq() != before+1 {
		t.Fatal("audit failure claimed work", err)
	}
	storage.failAudit = false
	_, err = claim("selected")
	wantCode(t, err, flow.CodeConflict)
	after := h.eng.LastSeq()
	failures := h.eng.EventsAfter(before, 1000)
	found := false
	for _, event := range failures {
		if event.Type == flow.EvSkillFetchFailed {
			found = true
			if event.Actor != "metronome" || event.Auth != nil {
				t.Fatal("internal skill failure inherited the claimant's identity", event)
			}
		}
	}
	if !found {
		t.Fatal("missing skill failure audit")
	}
	reload()
	_, err = claim("retry")
	wantCode(t, err, flow.CodeConflict)
	if h.eng.LastSeq() != after {
		t.Fatal("duplicate failure audit")
	}
	if err := h.store.PutSkillBlob(ctx(), store.BlobRecord(blob)); err != nil {
		t.Fatal(err)
	}
	storage.broken = false
	res := h.ok(claim("selected"))
	c, ok := flow.PlanClaimFrom(res)
	if !ok || c.SkillPin == nil || !skill.ValidDigest(c.BundleHash) {
		t.Fatal(c)
	}
	storage.broken = true
	reads := storage.reads
	// Active/blocked work and a full planning stage must not touch storage.
	_, err = claim("blocked")
	wantCode(t, err, flow.CodeNoWork)
	if storage.reads != reads {
		t.Fatal("blocked poll verified storage")
	}
	h.backlog(2)
	zero := 0
	h.ok(h.eng.SetWorkstreamLimits(ctx(), "operator", "", "default", flow.PartialLimits{Plan: &zero}))
	_, err = claim("full")
	wantCode(t, err, flow.CodeNoCapacity)
	if storage.reads != reads {
		t.Fatal("capacity poll verified storage")
	}
	// Registry edits must not rewrite the already selected run's pin on replay.
	policy.Skills[0].Commit = strings.Repeat("c", 40)
	h.cfg.Skills = policy
	reload()
	replay := h.ok(claim("selected"))
	c2, _ := flow.PlanClaimFrom(replay)
	if storage.reads != reads || !replay.Duplicate || c.BundleHash != c2.BundleHash {
		t.Fatal("duplicate verified storage or lost provenance")
	}
	// Updating execution revision must fence replay before touching blob storage.
	command := "other"
	h.ok(h.eng.SetDispatcher(ctx(), "operator", "", "default", ref.Name, flow.DispatcherPatch{SourcePatch: flow.SourcePatch{Command: &command}}))
	_, err = claim("selected")
	wantCode(t, err, flow.CodeConflict)
	if storage.reads != reads {
		t.Fatal("stale dispatcher read blob")
	}
	h.ok(h.eng.ReleaseRun(ctx(), "runner", "", c.RunID))
	one := 1
	h.ok(h.eng.SetWorkstreamLimits(ctx(), "operator", "", "default", flow.PartialLimits{Plan: &one}))
	h.eng.View(func(s *flow.State) { ref.Revision = s.Workstreams["default"].Dispatchers[ref.Name].Revision })
	hosted = flow.WithLoopRevision(flow.WithDispatcher(ctx(), ref), "default", ref.Name, ref.Revision)
	storage.broken = false
	next := h.ok(claim("new-pin"))
	changedPin, _ := flow.PlanClaimFrom(next)
	if changedPin.ItemID != c.ItemID || changedPin.SkillPin.Commit == c.SkillPin.Commit || changedPin.BundleHash == c.BundleHash {
		t.Fatal("changed skill metadata did not change the bundle")
	}
}

func TestSkillFailureReleaseValidationAndProposalProvenance(t *testing.T) {
	policy := skillPolicy("none")
	blob, err := skill.Build([]skill.Entry{{Path: "SKILL.md", Mode: 0100644, Data: []byte("instructions")}}, skill.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	policy.Skills[0].Digest = blob.Digest
	h := newHarness(t, func(c *flow.Config) {
		c.Skills = policy
		c.Loops = loopTestPolicy{}
		c.SafeIdentity = func(text string) bool { return !strings.Contains(text, "configured-sentinel") }
	})
	if err := h.store.PutSkillBlob(ctx(), store.BlobRecord(blob)); err != nil {
		t.Fatal(err)
	}
	h.backlog(1)
	spec := flow.DefaultDispatcherSpec()
	spec.Name = "build"
	spec.Command = "worker"
	spec.Runner = "runner"
	spec.Skill = "review"
	added := h.ok(h.eng.AddDispatcher(ctx(), "operator", "", "default", spec))
	ref := flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "stored", Revision: added.Events[0].Seq}
	claim := h.ok(h.eng.ClaimPlan(flow.WithDispatcher(ctx(), ref), "runner", "", "runner", "default", "I1"))
	grant, err := h.eng.RunGrant(claim.RunToken)
	if err != nil {
		t.Fatal(err)
	}
	own := flow.WithRunGrant(ctx(), grant)
	for _, bad := range []string{strings.Repeat("é", 251), "line\nbreak", "tab\tvalue", "\x00", "\xff", claim.RunToken, "configured-sentinel"} {
		before := h.eng.LastSeq()
		_, err := h.eng.ReleaseRun(own, "runner", "", grant.RunID, bad)
		wantCode(t, err, flow.CodeInvalid)
		if h.eng.LastSeq() != before || strings.Contains(err.Error(), bad) {
			t.Fatal("invalid error reflected or wrote", err)
		}
	}
	for _, actor := range []string{"runner", "operator"} {
		_, err := h.eng.ReleaseRun(ctx(), actor, "", grant.RunID, "failed")
		wantCode(t, err, flow.CodeForbidden)
	}
	proposal := h.ok(h.eng.ProposeRunPlan(own, "runner", "", grant.RunID, "I1", []flow.SliceSpec{{Title: "Example", Repo: "acme/app"}}, nil))
	found := false
	for _, e := range proposal.Events {
		if e.Type == flow.EvPlanProposed && strings.Contains(string(e.Data), blob.Digest) {
			found = true
		}
	}
	if !found {
		t.Fatal("proposal event lost skill")
	}
	h.eng = h.reload()
	h.eng.View(func(s *flow.State) {
		if s.Items["I1"].ProposalSkill == nil || s.Items["I1"].ProposalSkill.Digest != blob.Digest {
			t.Fatal("proposal replay lost skill")
		}
	})
}

func TestSkillStoredBlobTampering(t *testing.T) {
	for _, mutation := range []string{"UPDATE skill_blobs SET archive=x'00'", "UPDATE skill_blobs SET archive_sha256='sha256:invalid'", "DELETE FROM skill_blobs"} {
		t.Run(mutation, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "tracker.db")
			storage, err := store.OpenSQLite(t.Context(), path)
			if err != nil {
				t.Fatal(err)
			}
			defer storage.Close()
			blob, err := skill.Build([]skill.Entry{{Path: "SKILL.md", Mode: 0100644, Data: []byte("reviewed guidance")}}, skill.Limits{})
			if err != nil {
				t.Fatal(err)
			}
			if err := storage.PutSkillBlob(t.Context(), store.BlobRecord(blob)); err != nil {
				t.Fatal(err)
			}
			policy := skillPolicy("none")
			policy.Skills[0].Digest = blob.Digest
			cfg := flow.DefaultConfig()
			cfg.Skills = policy
			eng, err := flow.NewEngine(t.Context(), cfg, storage, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := eng.SyncBacklog(t.Context(), "owner", "", "default", []flow.BacklogItem{{Ref: "ACME-1", Title: "Example", Owner: "owner"}}); err != nil {
				t.Fatal(err)
			}
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.ExecContext(t.Context(), mutation); err != nil {
				t.Fatal(err)
			}
			hosted := flow.WithDispatcher(t.Context(), flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "config"})
			for i := 0; i < 2; i++ {
				result, err := eng.ClaimPlan(hosted, "runner", "retry", "runner", "default", "I1")
				wantCode(t, err, flow.CodeConflict)
				if result.RunToken != "" {
					t.Fatal("issued token for corrupt blob")
				}
				eng.View(func(s *flow.State) {
					if len(s.Runs) != 0 || s.Items["I1"].Status != flow.ItemReady || s.Items["I1"].HoldsPlan {
						t.Fatal("failed claim changed work")
					}
				})
				eng, err = flow.NewEngine(t.Context(), cfg, storage, nil)
				if err != nil {
					t.Fatal(err)
				}
			}
			failures := 0
			for _, e := range eng.EventsAfter(0, 1000) {
				if e.Type == flow.EvSkillFetchFailed {
					failures++
					if strings.Contains(string(e.Data), "invalid'") {
						t.Fatal("raw diagnostic in audit")
					}
				}
			}
			if failures != 1 {
				t.Fatal("failure not deduplicated", failures)
			}
			// Repairing the durable blob makes the original unsuccessful request claimable.
			if err := storage.PutSkillBlob(t.Context(), store.BlobRecord(blob)); err != nil {
				t.Fatal(err)
			}
			first, err := eng.ClaimPlan(hosted, "runner", "retry", "runner", "default", "I1")
			if err != nil {
				t.Fatal(err)
			}
			claim, _ := flow.PlanClaimFrom(first)
			grant, err := eng.RunGrant(first.RunToken)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := eng.ReleaseRun(flow.WithRunGrant(t.Context(), grant), "runner", "", grant.RunID); err != nil {
				t.Fatal(err)
			}
			again, err := eng.ClaimPlan(hosted, "runner", "new-claim", "runner", "default", "I1")
			if err != nil {
				t.Fatal(err)
			}
			same, _ := flow.PlanClaimFrom(again)
			if claim.RunID == same.RunID || claim.BundleHash != same.BundleHash || !skill.ValidDigest(claim.BundleHash) {
				t.Fatal("bundle includes transient run data")
			}
		})
	}
}

func TestSkillAmendProposalProvenance(t *testing.T) {
	for _, token := range []bool{true, false} {
		h := amendHarness(t, false, false)
		decideAmend(h, "change", 2, "JSON")
		blob, err := skill.Build([]skill.Entry{{Path: "SKILL.md", Mode: 0100644, Data: []byte("reviewed amend guidance")}}, skill.Limits{})
		if err != nil {
			t.Fatal(err)
		}
		policy := skillPolicy("none")
		policy.Skills[0].Digest = blob.Digest
		h.cfg.Skills = policy
		if err := h.store.PutSkillBlob(ctx(), store.BlobRecord(blob)); err != nil {
			t.Fatal(err)
		}
		h.eng = h.reload()
		hosted := flow.WithDispatcher(ctx(), flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "config"})
		result := h.ok(h.eng.ClaimPlan(hosted, "planner", "", "runner", "default", "I1"))
		c, _ := flow.PlanClaimFrom(result)
		identity := ctx()
		if token {
			grant, err := h.eng.RunGrant(result.RunToken)
			if err != nil {
				t.Fatal(err)
			}
			identity = flow.WithRunGrant(identity, grant)
		}
		result = h.ok(h.eng.ProposePlanForRun(identity, "planner", "", c.RunID, "I1", amendPatch()))
		found := false
		for _, e := range result.Events {
			if e.Type == flow.EvAmendProposed && strings.Contains(string(e.Data), blob.Digest) {
				found = true
			}
		}
		if !found {
			t.Fatal("amend event lost skill provenance")
		}
		h.eng = h.reload()
		if amend := h.item("I1").Amend; amend == nil || amend.Skill == nil || amend.Skill.Digest != blob.Digest {
			t.Fatal("amend replay lost skill")
		}
		revision := h.item("I1").Amend.Revision
		h.ok(h.eng.SendBackPlanAtRevision(ctx(), "pat", "", "I1", "Revise the patch", &revision))
		if h.item("I1").Amend.Skill != nil {
			t.Fatal("withdrawn amend retained attribution")
		}
	}
}

func TestSkillReleasePermissionsBeforeReplay(t *testing.T) {
	blob, err := skill.Build([]skill.Entry{{Path: "SKILL.md", Mode: 0100644, Data: []byte("reviewed")}}, skill.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	policy := skillPolicy("none")
	policy.Skills[0].Digest = blob.Digest
	h := newHarness(t, func(c *flow.Config) { c.Skills = policy })
	h.backlog(2)
	h.ok(h.eng.SeedOwners(ctx(), "operator", map[string][]string{"default": {"pat"}}))
	h.cfg.SignIn = true
	h.eng = h.reload()
	if err := h.store.PutSkillBlob(ctx(), store.BlobRecord(blob)); err != nil {
		t.Fatal(err)
	}
	hosted := flow.WithLocalLoop(flow.WithDispatcher(ctx(), flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "config"}))
	claim := h.ok(h.eng.ClaimPlan(hosted, "service", "", "runner", "default", "I1"))
	grant, err := h.eng.RunGrant(claim.RunToken)
	if err != nil {
		t.Fatal(err)
	}
	other := h.ok(h.eng.ClaimPlan(ctx(), "operator", "", "runner", "default", "I2"))
	otherGrant, err := h.eng.RunGrant(other.RunToken)
	if err != nil {
		t.Fatal(err)
	}
	own := flow.WithRunGrant(ctx(), grant)
	// A dispatcher grant works without a workstream role. Role-only and trusted
	// local callers may release normally but cannot attribute skill failures.
	refused := func(c context.Context, actor, key, message string, code flow.ErrorCode) {
		t.Helper()
		before := h.eng.LastSeq()
		res, err := h.eng.ReleaseRun(c, actor, key, grant.RunID, message)
		wantCode(t, err, code)
		if res.Duplicate || h.eng.LastSeq() != before {
			t.Fatal("refused release replayed or changed events")
		}
	}
	refused(ctx(), "visitor", "release", "", flow.CodeForbidden)
	refused(flow.WithRunGrant(ctx(), otherGrant), "operator", "release", "failed", flow.CodeForbidden)
	refused(ctx(), "operator", "release", "failed", flow.CodeForbidden)
	refused(hosted, "service", "release", "failed", flow.CodeForbidden)
	refused(own, "service", "release", strings.Repeat("x", 501), flow.CodeInvalid)
	h.eng.View(func(s *flow.State) {
		if s.Runs[grant.RunID].Closed || s.Items["I1"].PlanRunID != grant.RunID {
			t.Fatal("refusal changed active work")
		}
	})
	result := h.ok(h.eng.ReleaseRun(own, "service", "release", grant.RunID, strings.Repeat("é", 250)))
	if releaseEventCount(result, flow.EvSkillFetchFailed) != 1 || releaseEventCount(result, flow.EvRunClosed) != 1 {
		t.Fatal("release and audit were not committed together")
	}
	// Invalid or unauthorized retries must not recover the successful result.
	refused(ctx(), "visitor", "release", "", flow.CodeForbidden)
	refused(ctx(), "operator", "release", "failed", flow.CodeForbidden)
	refused(own, "service", "release", "line\nbreak", flow.CodeInvalid)
	h.ok(h.eng.ReleaseRun(ctx(), "pat", "owner-release", otherGrant.RunID))
	next := h.ok(h.eng.ClaimPlan(hosted, "service", "", "runner", "default", "I1"))
	nextGrant, err := h.eng.RunGrant(next.RunToken)
	if err != nil {
		t.Fatal(err)
	}
	result = h.ok(h.eng.ReleaseRun(flow.WithRunGrant(ctx(), nextGrant), "service", "", nextGrant.RunID, "failed again"))
	if releaseEventCount(result, flow.EvSkillFetchFailed) != 0 {
		t.Fatal("repeated digest failure was not deduplicated")
	}
	next = h.ok(h.eng.ClaimPlan(hosted, "service", "", "runner", "default", "I1"))
	nextClaim, _ := flow.PlanClaimFrom(next)
	h.ok(h.eng.ReleaseRun(ctx(), "operator", "", nextClaim.RunID))
}

func TestSkillClaimsVerifyOnlySelectedAuthorizedWork(t *testing.T) {
	for _, stage := range []string{"plan", "execute", "release"} {
		for _, explicit := range []bool{false, true} {
			t.Run(stage+map[bool]string{false: "/automatic", true: "/explicit"}[explicit], func(t *testing.T) {
				blob, err := skill.Build([]skill.Entry{{Path: "SKILL.md", Mode: 0100644, Data: []byte("reviewed")}}, skill.Limits{})
				if err != nil {
					t.Fatal(err)
				}
				policy := skillPolicy("none")
				policy.Skills[0].Digest = blob.Digest
				h := newHarness(t, func(c *flow.Config) { c.Skills = policy })
				storage := &deliveryStore{Memory: h.store, broken: true}
				reload := func() {
					h.eng, err = flow.NewEngine(ctx(), h.cfg, storage, h.clock.Now)
					if err != nil {
						t.Fatal(err)
					}
				}
				reload()
				hosted := flow.WithDispatcher(ctx(), flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "config"})
				claim := func(actor, key, target string) (flow.Result, error) {
					switch stage {
					case "plan":
						return h.eng.ClaimPlan(hosted, actor, key, "runner", "default", target)
					case "execute":
						return h.eng.Claim(hosted, actor, key, "runner", "default", target)
					default:
						return h.eng.ClaimRelease(hosted, actor, key, flow.ReleaseClaimRequest{Runner: "runner", Workstream: "default", Item: target})
					}
				}
				before := h.eng.LastSeq()
				_, err = claim("runner", "idle", "")
				wantCode(t, err, flow.CodeNoWork)
				if storage.reads != 0 || h.eng.LastSeq() != before {
					t.Fatal("idle poll accessed archive or wrote events")
				}
				if stage == "release" {
					h.readyRelease(2)
				} else {
					h.backlog(1)
					if stage == "execute" {
						h.approvedItem("I1", 1)
					}
				}
				h.ok(h.eng.SeedOwners(ctx(), "operator", map[string][]string{"default": {"pat"}}))
				h.ok(h.eng.AddCollaborator(ctx(), "operator", "", "default", "runner"))
				h.cfg.SignIn = true
				reload()
				target := ""
				if explicit {
					target = "I1"
					if stage == "execute" {
						target = "I1.1"
					}
				}
				before = h.eng.LastSeq()
				_, err = claim("visitor", "selected", target)
				wantCode(t, err, flow.CodeForbidden)
				if storage.reads != 0 || h.eng.LastSeq() != before {
					t.Fatal("unauthorized claim accessed archive or wrote events")
				}
				var runs int
				h.eng.View(func(s *flow.State) { runs = len(s.Runs) })
				_, err = claim("runner", "selected", target)
				wantCode(t, err, flow.CodeConflict)
				if storage.reads != 1 || h.eng.LastSeq() != before+1 || h.eng.EventsAfter(before, 10)[0].Type != flow.EvSkillFetchFailed {
					t.Fatal("selected failure did not verify and audit once")
				}
				h.eng.View(func(s *flow.State) {
					if len(s.Runs) != runs || s.Items["I1"].PlanRunID != "" || s.Items["I1"].ReleaseRunID != "" {
						t.Fatal("failed claim created a run")
					}
					if stage == "execute" && (s.Slices["I1.1"].Status != flow.SliceQueued || s.Slices["I1.1"].HoldsExecute || s.Slices["I1.1"].HoldsReview) {
						t.Fatal("failed execute claim changed status or allocated slots")
					}
				})
				if err := storage.PutSkillBlob(ctx(), store.BlobRecord(blob)); err != nil {
					t.Fatal(err)
				}
				storage.broken = false
				fresh := h.ok(claim("runner", "selected", target))
				storage.broken = true
				reads := storage.reads
				duplicate := h.ok(claim("runner", "selected", target))
				if !duplicate.Duplicate || storage.reads != reads || duplicate.RunToken == "" || fresh.RunToken == "" {
					t.Fatal("duplicate claim lost token or verified storage")
				}
				h.ok(h.eng.RemoveCollaborator(ctx(), "operator", "", "default", "runner"))
				before = h.eng.LastSeq()
				_, err = claim("runner", "selected", target)
				wantCode(t, err, flow.CodeForbidden)
				if storage.reads != reads || h.eng.LastSeq() != before {
					t.Fatal("revoked replay accessed archive or wrote events")
				}
			})
		}
	}
}
