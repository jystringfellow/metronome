package flow_test

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/githubapp"
)

func TestValidateLinkTemplate(t *testing.T) {
	for _, raw := range []string{"", "https://example.com", "https://example.com/{task}/{run}/{slice}?task={task}&run={run}&slice={slice}", "http://LOCALHOST:8080/{task}", "http://127.0.0.1/{run}", "http://[::1]/{slice}"} {
		if err := flow.ValidateLinkTemplate(raw); err != nil {
			t.Errorf("valid template: %v", err)
		}
	}
	for _, raw := range []string{
		"http://example.com/{task}", "javascript:alert(1)", "ftp://example.com/{task}", "https://user@example.com/{task}",
		"https://example.com/#", "https://example.com/#fragment", "{run}://example.com/", "https://{task}/", "https://example.com:{run}/", "https://{task}@example.com/",
		"https://example.com/{unknown}", "https://example.com/{task", "https://example.com/task}", "https://example.com/{{task}}", "https://example.com/?",
		"https://example.com/../x", "https://example.com/%2e%2e/x", "https://example.com/./x", "https://example.com/%2F", "https://example.com/%25", "https://example.com//x", "https://example.com/a\\b", "https://example.com/a;b", "https://example.com/%3f", "https://example.com/%23", "https://example.com/%00", "https://example.com/%ff", "https://example.com/%xx", "https://example.com/a b", "https://example.com/\n", "https://example.com/\u00a0", "https://example.com/\xff",
	} {
		if err := flow.ValidateLinkTemplate(raw); err == nil {
			t.Errorf("accepted %q", raw)
		} else if strings.Contains(err.Error(), raw) {
			t.Fatal("error echoes raw input")
		}
	}
}

func TestRemoteRunURL(t *testing.T) {
	cfg := flow.DefaultConfig()
	cfg.SafeIdentity = func(v string) bool {
		return !strings.Contains(v, "captured-secret") && !flow.HoldsRunToken(v) && githubapp.Redact(v) == v
	}
	d := &flow.StoredDispatcher{Revision: 7}
	s := &flow.State{Workstreams: map[string]*flow.Workstream{"default": {Dispatchers: map[string]*flow.StoredDispatcher{"build": d}}}}
	run := &flow.Run{ID: "R1", SliceID: "I1.1", RemoteTask: "a/b?c#d%e&f=g+h i", RemoteStatus: []string{"private-status"}, Dispatcher: &flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "stored", Revision: 7}}
	for _, stage := range []string{"", "plan", "release"} {
		run.Stage = stage
		for _, template := range []string{"https://example.com/tasks/{task}?fixed=yes&run={run}", "https://example.com/tasks?task={task}&fixed=yes&run={run}"} {
			d.LinkTemplate = template
			got := s.RemoteRunURL(cfg, run)
			if got == "" {
				t.Fatal("escaped link was omitted")
			}
			u, err := url.Parse(got)
			if err != nil || u.Host != "example.com" || u.Query().Get("fixed") != "yes" || u.Query().Get("run") != "R1" || strings.Contains(got, "private-status") {
				t.Fatalf("unsafe URL %q: %v", got, err)
			}
			if strings.Contains(template, "?task=") {
				if u.Query().Get("task") != run.RemoteTask || len(u.Query()) != 3 || strings.Contains(got, "+") {
					t.Fatalf("query expansion: %s", got)
				}
			} else if u.Path != "/tasks/"+run.RemoteTask {
				t.Fatalf("path expansion: %s", got)
			}
		}
	}
	d.LinkTemplate = "https://example.com/{slice}"
	run.SliceID = ""
	if s.RemoteRunURL(cfg, run) != "" {
		t.Fatal("missing slice expanded")
	}
	run.SliceID = "I1.1"
	for _, mutate := range []func(){
		func() { run.RemoteTask = "" }, func() { d.LinkTemplate = "" }, func() { run.Closed = true }, func() { run.Dispatcher.Revision = 8 }, func() { run.Dispatcher.Origin = "other" }, func() { run.Dispatcher = nil },
	} {
		old := *run
		ref := *run.Dispatcher
		template := d.LinkTemplate
		mutate()
		if s.RemoteRunURL(cfg, run) != "" {
			t.Fatal("invalid attribution expanded")
		}
		*run = old
		run.Dispatcher = &ref
		d.LinkTemplate = template
	}
	for _, secret := range []string{"captured-secret", "ghp_" + strings.Repeat("a", 36), "mrt_R1_" + strings.Repeat("a", 43), filepath.Join(os.TempDir(), "metronome-run-private"), "/tmp/metronome-run-private"} {
		for _, inTemplate := range []bool{false, true} {
			run.RemoteTask = "ordinary"
			d.LinkTemplate = "https://example.com/{task}"
			if inTemplate {
				d.LinkTemplate = "https://example.com/" + secret + "/{task}"
			} else {
				run.RemoteTask = secret
			}
			if s.RemoteRunURL(cfg, run) != "" {
				t.Errorf("credential was exposed (%v)", inTemplate)
			}
		}
	}
	run.RemoteTask = strings.Repeat("a", 43)
	d.LinkTemplate = "https://example.com/mrt_R1_{task}"
	if s.RemoteRunURL(cfg, run) != "" {
		t.Fatal("assembled run token exposed")
	}
	run.RemoteTask = "secret"
	d.LinkTemplate = "https://example.com/captured-{task}"
	if s.RemoteRunURL(cfg, run) != "" {
		t.Fatal("assembled secret exposed")
	}
	run.RemoteTask = ".."
	d.LinkTemplate = "https://example.com/{task}"
	if s.RemoteRunURL(cfg, run) != "" {
		t.Fatal("traversal expanded")
	}
}

func TestRemoteRunURLDotSegments(t *testing.T) {
	dispatcher := &flow.StoredDispatcher{Revision: 1}
	state := &flow.State{Workstreams: map[string]*flow.Workstream{
		"default": {Dispatchers: map[string]*flow.StoredDispatcher{"build": dispatcher}},
	}}
	run := &flow.Run{ID: "R1", SliceID: "I1.1", Dispatcher: &flow.DispatcherRef{
		Workstream: "default", Name: "build", Origin: "stored", Revision: 1,
	}}
	for _, test := range []struct {
		name, template, task, want string
	}{
		{"literal dot", "https://example.com/tasks/{task}", ".", ""},
		{"literal parent", "https://example.com/tasks/{task}", "..", ""},
		{"encoded prefix", "https://example.com/tasks/%2e{task}", ".", ""},
		{"encoded suffix", "https://example.com/tasks/{task}%2e", ".", ""},
		{"uppercase prefix", "https://example.com/tasks/%2E{task}", ".", ""},
		{"uppercase suffix", "https://example.com/tasks/{task}%2E", ".", ""},
		{"escaped slash", "https://example.com/tasks/{task}", "a/b", "https://example.com/tasks/a%2Fb"},
		{"escaped percent", "https://example.com/tasks/{task}", "%2e", "https://example.com/tasks/%252e"},
		{"dot in ordinary segment", "https://example.com/tasks/%2e{task}", "task", "https://example.com/tasks/%2etask"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := flow.ValidateLinkTemplate(test.template); err != nil {
				t.Fatalf("valid static template refused: %v", err)
			}
			dispatcher.LinkTemplate, run.RemoteTask = test.template, test.task
			if got := state.RemoteRunURL(flow.DefaultConfig(), run); got != test.want {
				t.Fatalf("expanded URL = %q, want %q", got, test.want)
			}
		})
	}
}

func TestAddDispatcherRejectsInvalidLinkTemplate(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) { cfg.Loops = loopTestPolicy{} })
	spec := flow.DefaultDispatcherSpec()
	spec.Name, spec.Command, spec.Runner = "build", "worker", "runner"
	spec.LinkTemplate = "http://example.com/refused-template"
	before := len(h.eng.EventsAfter(0, 1000))
	_, err := h.eng.AddDispatcher(ctx(), "operator", "", "default", spec)
	wantCode(t, err, flow.CodeInvalid)
	if strings.Contains(err.Error(), spec.LinkTemplate) {
		t.Fatal("invalid add echoed raw template")
	}
	if len(h.eng.EventsAfter(0, 1000)) != before {
		t.Fatal("invalid add appended events")
	}
	h.eng.View(func(s *flow.State) {
		if len(s.Workstreams["default"].Dispatchers) != 0 {
			t.Fatal("invalid add created a dispatcher")
		}
	})
}

func TestDispatcherTemplateUpdateKeepsRecordedRun(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) { cfg.Loops = loopTestPolicy{} })
	h.ok(h.eng.SeedOwners(ctx(), "pat", map[string][]string{"default": {"pat"}}))
	h.backlog(1)
	h.approvedItem("I1", 1)
	spec := flow.DefaultDispatcherSpec()
	spec.Name, spec.Command, spec.Runner, spec.Remote = "build", "worker", "runner", true
	added := h.ok(h.eng.AddDispatcher(ctx(), "pat", "", "default", spec))
	ref := flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "stored", Revision: added.Events[0].Seq}
	hosted := flow.WithDispatcher(ctx(), ref)
	claim, _ := flow.ClaimFrom(h.ok(h.eng.Claim(hosted, "runner", "", "runner", "default", "I1.1")))
	h.ok(h.eng.RecordRemoteTask(hosted, "runner", "", claim.RunID, "T1", []string{"status"}))
	for _, template := range []string{"https://example.com/{task}", "https://example.com/?task={task}", ""} {
		result := h.ok(h.eng.SetDispatcher(ctx(), "pat", "", "default", "build", flow.DispatcherPatch{LinkTemplate: &template}))
		if len(result.Events) != 1 || result.Events[0].Type != flow.EvDispatcherSet {
			t.Fatalf("audit = %+v", result.Events)
		}
		replay := h.reload()
		replay.View(func(s *flow.State) {
			if d := s.Workstreams["default"].Dispatchers["build"]; d.Revision != ref.Revision || d.ConfigRevision != ref.Revision || s.Runs[claim.RunID].Closed {
				t.Fatal("template edit changed execution identity")
			}
			if got := s.RemoteRunURL(h.cfg, s.Runs[claim.RunID]); (got != "") != (template != "") {
				t.Fatalf("URL = %q", got)
			}
		})
		if len(replay.RecoverableRuns(ref, "runner", "execute", h.clock.now)) != 1 {
			t.Fatal("run not recoverable")
		}
	}
	bad := "http://example.com/private-input"
	before := len(h.eng.EventsAfter(0, 1000))
	_, err := h.eng.SetDispatcher(ctx(), "pat", "", "default", "build", flow.DispatcherPatch{LinkTemplate: &bad})
	if err == nil || strings.Contains(err.Error(), bad) || len(h.eng.EventsAfter(0, 1000)) != before {
		t.Fatal("invalid update was not isolated")
	}
}

func TestDispatcherFieldChangesKeepRemoteRuns(t *testing.T) {
	for _, test := range []struct {
		name  string
		patch flow.DispatcherPatch
	}{
		{"command", flow.DispatcherPatch{SourcePatch: flow.SourcePatch{Command: new("other")}}},
		{"params", flow.DispatcherPatch{SourcePatch: flow.SourcePatch{Params: new(map[string]string{"mode": "other"})}}},
		{"every", flow.DispatcherPatch{SourcePatch: flow.SourcePatch{Every: new("6m")}}},
		{"runner", flow.DispatcherPatch{Runner: new("other")}},
		{"stage", flow.DispatcherPatch{Stage: new("plan")}},
		{"assigned", flow.DispatcherPatch{Assigned: new(true)}},
		{"concurrency", flow.DispatcherPatch{Concurrency: new(2)}},
		{"remote", flow.DispatcherPatch{Remote: new(false)}},
		{"poll", flow.DispatcherPatch{Poll: new("1s")}},
		{"idle", flow.DispatcherPatch{Idle: new("40s")}},
		{"max_idle", flow.DispatcherPatch{MaxIdle: new("6m")}},
		{"max_failures", flow.DispatcherPatch{MaxFailures: new(4)}},
		{"open_pr", flow.DispatcherPatch{OpenPR: new(true)}},
		{"pr_base", flow.DispatcherPatch{PRBase: new("main")}},
		{"draft", flow.DispatcherPatch{Draft: new(true)}},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newHarness(t, func(cfg *flow.Config) { cfg.Loops = loopTestPolicy{} })
			h.ok(h.eng.SeedOwners(ctx(), "pat", map[string][]string{"default": {"pat"}}))
			h.backlog(1)
			h.approvedItem("I1", 1)
			spec := flow.DefaultDispatcherSpec()
			spec.Name, spec.Command, spec.Runner, spec.Remote = "build", "worker", "runner", true
			if test.name == "pr_base" || test.name == "draft" {
				spec.OpenPR = true
			}
			ref := flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "stored", Revision: h.ok(h.eng.AddDispatcher(ctx(), "pat", "", "default", spec)).Events[0].Seq}
			hosted := flow.WithDispatcher(ctx(), ref)
			claim, _ := flow.ClaimFrom(h.ok(h.eng.Claim(hosted, "runner", "", "runner", "default", "I1.1")))
			h.ok(h.eng.RecordRemoteTask(hosted, "runner", "", claim.RunID, "T1", []string{"status"}))
			change := h.ok(h.eng.SetDispatcher(ctx(), "pat", "", "default", "build", test.patch))
			wantEvent, wantOutcome := flow.EvDispatcherUpdatePending, "pending"
			switch test.name {
			case "every", "concurrency", "poll", "idle", "max_idle", "max_failures":
				wantEvent, wantOutcome = flow.EvDispatcherTuned, "applied_in_place"
			}
			if len(change.Events) != 1 || change.Events[0].Type != wantEvent || change.Dispatcher.Outcome != wantOutcome {
				t.Fatalf("field edit: %+v", change)
			}
			h.reload().View(func(s *flow.State) {
				if s.Runs[claim.RunID].Closed || s.Workstreams["default"].Dispatchers["build"].Revision != ref.Revision {
					t.Fatal("field edit closed a remote run or advanced revision")
				}
			})
		})
	}
}

func TestTemplateUpdatePreservesEveryStage(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) { cfg.Loops = loopTestPolicy{} })
	h.ok(h.eng.SeedOwners(ctx(), "pat", map[string][]string{"default": {"pat"}}))
	h.backlog(3)
	h.approvedItem("I1", 1)
	h.ok(h.eng.PRMerged(ctx(), "github", "", h.claimAndApprove(), ""))
	spec := flow.DefaultDispatcherSpec()
	spec.Name, spec.Command, spec.Runner = "build", "worker", "planner"
	ref := flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "stored", Revision: h.ok(h.eng.AddDispatcher(ctx(), "pat", "", "default", spec)).Events[0].Seq}
	hosted := flow.WithDispatcher(ctx(), ref)
	plan, _ := flow.PlanClaimFrom(h.ok(h.eng.ClaimPlan(hosted, "planner", "", "planner", "default", "I2")))
	release, _ := flow.ReleaseClaimFrom(h.ok(h.eng.ClaimRelease(hosted, "planner", "", flow.ReleaseClaimRequest{Runner: "planner", Workstream: "default"})))
	h.approvedItem("I3", 1)
	execute, _ := flow.ClaimFrom(h.ok(h.eng.Claim(hosted, "planner", "", "planner", "default", "I3.1")))
	for _, id := range []string{plan.RunID, release.RunID, execute.RunID} {
		h.ok(h.eng.RecordRemoteTask(hosted, "planner", "", id, "T1", []string{"status"}))
	}
	template := "https://example.com/{task}/{run}"
	update := h.ok(h.eng.SetDispatcher(ctx(), "pat", "template", "default", "build", flow.DispatcherPatch{LinkTemplate: &template}))
	if len(update.Events) != 1 {
		t.Fatal("template released runs")
	}
	if retry := h.ok(h.eng.SetDispatcher(ctx(), "pat", "template", "default", "build", flow.DispatcherPatch{LinkTemplate: &template})); !retry.Duplicate {
		t.Fatal("retry not idempotent")
	}
	if unchanged := h.ok(h.eng.SetDispatcher(ctx(), "pat", "", "default", "build", flow.DispatcherPatch{LinkTemplate: &template})); len(unchanged.Events) != 0 {
		t.Fatal("unchanged update emitted events")
	}
	replay := h.reload()
	for _, stage := range []string{"execute", "plan", "release"} {
		if len(replay.RecoverableRuns(ref, "planner", stage, h.clock.now)) != 1 {
			t.Fatalf("lost %s run", stage)
		}
	}
}

func TestStoredLinkTemplateSafety(t *testing.T) {
	prefix := "https://example.com/{task}?value="
	for _, test := range []struct {
		name, value string
		valid       bool
	}{
		{"ordinary", "ordinary", true},
		{"run token", "mrt_R1_" + strings.Repeat("a", 43), false},
		{"credential", "ghp_" + strings.Repeat("a", 36), false},
		{"identity", "captured-secret", false},
		{"temporary directory", filepath.Join(filepath.Clean(os.TempDir()), "metronome-run-private"), false},
		{"fallback directory", "/tmp/metronome-run-private", false},
		{"byte limit", strings.Repeat("a", 2048-len(prefix)), true},
		{"over byte limit", strings.Repeat("a", 2049-len(prefix)), false},
		{"multibyte limit", strings.Repeat("a", 2046-len(prefix)) + "é", true},
		{"multibyte over limit", strings.Repeat("a", 2047-len(prefix)) + "é", false},
	} {
		for _, set := range []bool{false, true} {
			t.Run(test.name+map[bool]string{false: "/add", true: "/set"}[set], func(t *testing.T) {
				h := newHarness(t, func(cfg *flow.Config) {
					cfg.Loops = loopTestPolicy{}
					cfg.SafeIdentity = func(v string) bool { return !strings.Contains(v, "captured-secret") }
				})
				spec := flow.DefaultDispatcherSpec()
				spec.Name, spec.Command, spec.Runner, spec.LinkTemplate = "build", "worker", "runner", prefix+"safe"
				var revision int64
				if set {
					revision = h.ok(h.eng.AddDispatcher(ctx(), "operator", "", "default", spec)).Events[0].Seq
				}
				before := h.eng.LastSeq()
				template := prefix + test.value
				var err error
				if set {
					_, err = h.eng.SetDispatcher(ctx(), "operator", "", "default", "build", flow.DispatcherPatch{LinkTemplate: &template})
				} else {
					spec.LinkTemplate = template
					_, err = h.eng.AddDispatcher(ctx(), "operator", "", "default", spec)
				}
				if test.valid {
					if err != nil {
						t.Fatal(err)
					}
					h.ok(h.eng.SetDispatcher(ctx(), "operator", "", "default", "build", flow.DispatcherPatch{}))
					h.reload().View(func(s *flow.State) {
						if s.Workstreams["default"].Dispatchers["build"].LinkTemplate != template {
							t.Fatal("omitted patch changed template")
						}
					})
					empty := ""
					h.ok(h.eng.SetDispatcher(ctx(), "operator", "", "default", "build", flow.DispatcherPatch{LinkTemplate: &empty}))
					return
				}
				wantCode(t, err, flow.CodeInvalid)
				if strings.Contains(err.Error(), template) || strings.Contains(err.Error(), test.value) || h.eng.LastSeq() != before {
					t.Fatal("unsafe write leaked input or appended event")
				}
				h.reload().View(func(s *flow.State) {
					d := s.Workstreams["default"].Dispatchers["build"]
					if !set && d != nil || set && (d == nil || d.Revision != revision || d.LinkTemplate != prefix+"safe") {
						t.Fatal("rejected write changed stored dispatcher")
					}
				})
			})
		}
	}
}

func TestStoredUnsafeLinkTemplateCanOnlyBeCleared(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) {
		cfg.Loops = loopTestPolicy{}
		cfg.SafeIdentity = func(v string) bool { return !strings.Contains(v, "captured-secret") }
	})
	spec := flow.DefaultDispatcherSpec()
	spec.Name, spec.Command, spec.Runner = "build", "worker", "runner"
	h.ok(h.eng.AddDispatcher(ctx(), "operator", "", "default", spec))
	h.eng.View(func(s *flow.State) {
		s.Workstreams["default"].Dispatchers["build"].LinkTemplate = "https://example.com/captured-secret/{task}"
	})
	before := h.eng.LastSeq()
	_, err := h.eng.SetDispatcher(ctx(), "operator", "", "default", "build", flow.DispatcherPatch{Runner: new("other")})
	wantCode(t, err, flow.CodeInvalid)
	if h.eng.LastSeq() != before || strings.Contains(err.Error(), "captured-secret") {
		t.Fatal("unsafe effective template was persisted or exposed")
	}
	h.ok(h.eng.SetDispatcher(ctx(), "operator", "", "default", "build", flow.DispatcherPatch{LinkTemplate: new("")}))
	h.reload().View(func(s *flow.State) {
		if s.Workstreams["default"].Dispatchers["build"].LinkTemplate != "" {
			t.Fatal("unsafe template not cleared")
		}
	})
}

func TestDispatcherTemplateDuringPendingDrain(t *testing.T) {
	for _, confirmed := range []bool{false, true} {
		t.Run(map[bool]string{false: "unconfirmed", true: "confirmed"}[confirmed], func(t *testing.T) {
			h := newHarness(t, func(cfg *flow.Config) { cfg.Loops = loopTestPolicy{} })
			h.backlog(1)
			h.approvedItem("I1", 2)
			spec := flow.DefaultDispatcherSpec()
			spec.Name, spec.Command, spec.Runner, spec.Remote = "build", "worker", "runner", true
			added := h.ok(h.eng.AddDispatcher(ctx(), "operator", "", "default", spec))
			ref := flow.DispatcherRef{Workstream: "default", Name: "build", Origin: "stored", Revision: added.Events[0].Seq}
			hosted := flow.WithDispatcher(ctx(), ref)
			claim, _ := flow.ClaimFrom(h.ok(h.eng.Claim(hosted, "runner", "claim", "runner", "default", "I1.1")))
			h.ok(h.eng.RecordRemoteTask(hosted, "runner", "", claim.RunID, "T1", []string{"status"}))
			// Mixed execution/metadata changes retain the desired template.
			h.ok(h.eng.SetDispatcher(ctx(), "operator", "", "default", "build", flow.DispatcherPatch{Runner: new("next"), LinkTemplate: new("https://example.com/desired/{task}")}))
			var configRevision int64
			h.eng.View(func(s *flow.State) { configRevision = s.Workstreams["default"].Dispatchers["build"].ConfigRevision })
			for _, template := range []string{"https://example.com/live/{task}", "", "https://example.com/final/{task}"} {
				patch := flow.DispatcherPatch{LinkTemplate: &template}
				change := h.ok(h.eng.SetDispatcher(ctx(), "operator", "template-"+template, "default", "build", patch))
				if len(change.Events) != 1 || change.Events[0].Type != flow.EvDispatcherSet || change.Dispatcher.Outcome != "pending" || len(change.Dispatcher.PendingRuns) != 1 {
					t.Fatalf("metadata change = %+v", change)
				}
				retry := h.ok(h.eng.SetDispatcher(ctx(), "operator", "template-"+template, "default", "build", patch))
				if !retry.Duplicate || retry.Dispatcher.Outcome != "pending" {
					t.Fatalf("metadata replay = %+v", retry)
				}
				h.eng = h.reload()
				h.eng.View(func(s *flow.State) {
					d := s.Workstreams["default"].Dispatchers["build"]
					if d.Revision != ref.Revision || d.ConfigRevision != configRevision || d.Pending == nil || d.Runner != "runner" || d.Pending.Spec.Runner != "next" || d.LinkTemplate != template || d.Pending.Spec.LinkTemplate != template || s.Runs[claim.RunID].Closed {
						t.Fatalf("metadata lost pending state: %+v", d)
					}
					if got := s.RemoteRunURL(h.cfg, s.Runs[claim.RunID]); (got != "") != (template != "") {
						t.Fatalf("live link = %q", got)
					}
				})
				if len(h.eng.RecoverableRuns(ref, "runner", "execute", h.clock.now)) != 1 {
					t.Fatal("metadata lost recoverable run")
				}
				_, err := h.eng.Claim(hosted, "runner", "new", "runner", "default", "I1.2")
				wantCode(t, err, flow.CodeConflict)
				unchanged := h.ok(h.eng.SetDispatcher(ctx(), "operator", "", "default", "build", flow.DispatcherPatch{}))
				if len(unchanged.Events) != 0 || unchanged.Dispatcher.Outcome != "pending" {
					t.Fatalf("omitted template = %+v", unchanged)
				}
			}
			// A scheduling patch still composes with the desired execution and metadata.
			h.ok(h.eng.SetDispatcher(ctx(), "operator", "", "default", "build", flow.DispatcherPatch{Concurrency: new(3)}))
			h.ok(h.eng.ReleaseRunWith(hosted, "runner", "", claim.RunID, confirmed))
			h.eng = h.reload()
			h.eng.View(func(s *flow.State) {
				d := s.Workstreams["default"].Dispatchers["build"]
				if d.Pending != nil || d.Runner != "next" || d.LinkTemplate != "https://example.com/final/{task}" || d.Concurrency != 3 || d.Revision == ref.Revision {
					t.Fatalf("promotion lost desired fields: %+v", d)
				}
				holds := 0
				for _, flag := range s.Flags {
					if !flag.Closed && flag.UnconfirmedRemote != nil {
						holds++
					}
				}
				if (holds == 1) == confirmed {
					t.Fatalf("termination holds = %d, confirmed = %v", holds, confirmed)
				}
			})
		})
	}
}

func TestDispatcherMixedTuningAndTemplate(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) { cfg.Loops = loopTestPolicy{} })
	spec := flow.DefaultDispatcherSpec()
	spec.Name, spec.Command, spec.Runner = "build", "worker", "runner"
	added := h.ok(h.eng.AddDispatcher(ctx(), "operator", "", "default", spec))
	changed := h.ok(h.eng.SetDispatcher(ctx(), "operator", "", "default", "build", flow.DispatcherPatch{Concurrency: new(3), LinkTemplate: new("https://example.com/{task}")}))
	if len(changed.Events) != 1 || changed.Events[0].Type != flow.EvDispatcherTuned || changed.Dispatcher.Outcome != "applied_in_place" {
		t.Fatalf("mixed tuning = %+v", changed)
	}
	h.reload().View(func(s *flow.State) {
		d := s.Workstreams["default"].Dispatchers["build"]
		if d.Revision != added.Events[0].Seq || d.ConfigRevision != changed.Events[0].Seq || d.Concurrency != 3 || d.LinkTemplate != "https://example.com/{task}" {
			t.Fatalf("mixed tuning replay = %+v", d)
		}
	})
}
