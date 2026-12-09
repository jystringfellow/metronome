package cli_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/oidc/oidctest"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestConfiguredForkAdoptionBrief(t *testing.T) {
	for _, format := range []string{"text", "json"} {
		cfg := operatedConfig()
		cfg.Forks = map[string]string{"acme/app": "example/app"}
		e := newEnvWithConfig(t, store.NewMemory(), nil, cfg)
		pr := adoptablePR()
		pr.CrossRepository = true
		pr.HeadRepo = "example/app"
		pr.HeadChecks = github.ChecksFailure
		if out, code := e.adoptionCommand(adoptionPRs{12: pr}, "adopt", "acme/app#12"); code != 0 {
			t.Fatal(code, out)
		}
		args := []string{"next", "--runner", "example", "--slice", "I1.1"}
		if format == "json" {
			args = append(args, "--json")
		}
		out := e.ok("sam", args...)
		if format == "json" {
			if decodeBrief(t, out)["slice"]["push_repo"] != "example/app" {
				t.Fatal(out)
			}
		} else if !strings.Contains(out, "push to:   example/app") {
			t.Fatal(out)
		}
	}
}

func TestGitHubAdoptRefusesOtherFork(t *testing.T) {
	for _, configured := range []bool{false, true} {
		cfg := operatedConfig()
		if configured {
			cfg.Forks = map[string]string{"acme/app": "example/app"}
		}
		e := newEnvWithConfig(t, store.NewMemory(), nil, cfg)
		pr := adoptablePR()
		pr.HeadRepo, pr.CrossRepository = "other/app", true
		out, code := e.adoptionCommand(adoptionPRs{12: pr}, "adopt", "acme/app#12")
		want := "acme/app#12 comes from a fork (other/app); runners cannot push to it, so Metronome does not adopt it"
		if configured {
			want = "acme/app#12 comes from other/app, not the configured fork example/app"
		}
		if code != 1 || !strings.Contains(out, want) || len(e.board().Slices) != 0 {
			t.Fatal(code, out)
		}
	}
}

func TestGitHubPollAdoptsConfiguredForks(t *testing.T) {
	cfg := operatedConfig()
	cfg.Forks = map[string]string{"acme/app": "example/app"}
	e := newEnvWithConfig(t, store.NewMemory(), nil, cfg)
	e.ok("operator", "workstream", "set", "default", "--adopt-label", "metronome:adopt")
	labelled, linked, wrong := adoptablePR(), adoptablePR(), adoptablePR()
	for _, pr := range []*github.PullRequest{labelled, linked, wrong} {
		pr.CrossRepository = true
		pr.HeadRepo = "example/app"
	}
	linked.Number, linked.HeadRef, linked.Labels = 13, "linked", nil
	wrong.Number, wrong.HeadRef, wrong.HeadRepo = 14, "wrong", "other/app"
	backlog := e.file("backlog.json", api.BacklogRequest{Items: []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "sam", PRs: []string{"acme/app#13"}}}})
	e.ok("sam", "backlog", "sync", backlog)
	if out, code := e.adoptionCommand(adoptionPRs{12: labelled, 13: linked, 14: wrong}, "poll", "--adopt-repo", "acme/app"); code != 0 {
		t.Fatal(code, out)
	}
	board := e.board()
	if len(board.Slices) != 2 || board.Slices[0].PR.Number != 13 || board.Slices[1].PR.Number != 12 {
		t.Fatal(board.Slices)
	}
	for _, sl := range board.Slices {
		if sl.PushRepo != "example/app" || sl.Status != flow.SliceInReview {
			t.Fatal(sl)
		}
	}
}

type adoptionPRs map[int]*github.PullRequest

func (prs adoptionPRs) Activity(_ context.Context, _ string, number int) (*github.Activity, error) {
	pr := prs[number]
	if pr == nil {
		return nil, nil
	}
	activity := fixtureActivity(&pr.Snapshot)
	for _, review := range pr.Reviews {
		activity.ReviewBodies = append(activity.ReviewBodies, github.ReviewBody{State: review.State, CommitSHA: review.CommitSHA,
			Comment: github.Comment{ID: review.ID, Author: github.Author{Login: review.Author, Person: true}, CreatedAt: review.SubmittedAt}})
	}
	return activity, nil
}

func (adoptionPRs) CanWrite(context.Context, string, string) (bool, error) { return false, nil }
func (adoptionPRs) ReplyToThread(context.Context, string, int, string, string) (string, error) {
	return "", nil
}
func (adoptionPRs) ResolveThread(context.Context, string, string) error { return nil }
func (adoptionPRs) CommentOnPR(context.Context, string, int, string) (string, error) {
	return "", nil
}

func (prs adoptionPRs) PR(_ context.Context, _ string, number int) (*github.PullRequest, error) {
	return prs[number], nil
}
func (prs adoptionPRs) LabelledPRs(_ context.Context, _, label string) ([]github.LabelledPR, error) {
	var result []github.LabelledPR
	for _, pr := range prs {
		for _, name := range pr.Labels {
			if name == label {
				result = append(result, github.LabelledPR{Number: pr.Number, CrossRepository: pr.CrossRepository, Labels: pr.Labels})
				break
			}
		}
	}
	return result, nil
}

func adoptablePR() *github.PullRequest {
	return &github.PullRequest{Snapshot: github.Snapshot{Repo: "acme/app", Number: 12, HeadSHA: "abc", State: github.PROpen, HeadChecks: github.ChecksSuccess}, Title: "Export", Author: "pat", HeadRef: "feature-x", HeadRepo: "acme/app", Labels: []string{"metronome:adopt"}}
}

func (e *env) adoptionCommand(prs adoptionPRs, args ...string) (string, int) {
	e.t.Helper()
	var out, errOut bytes.Buffer
	code := cli.RunWithDeps(e.t.Context(), append([]string{"--server", "http://metronome.test", "--as", "github", "github"}, args...), &out, &errOut, cli.Deps{HTTP: e.http, PullRequests: prs})
	return out.String() + errOut.String(), code
}

func TestGitHubAdoptCommand(t *testing.T) {
	e := newEnv(t)
	e.ok("pat", "workstream", "create", "example")
	pr := adoptablePR()
	prs := adoptionPRs{12: pr}
	out, code := e.adoptionCommand(prs, "adopt", "acme/app#12", "--workstream", "example")
	if code != 0 || !strings.Contains(out, "adopted as I1") || !strings.Contains(out, "ready-for-review") {
		t.Fatal(code, out)
	}
	board := e.board()
	if len(board.Items) != 1 || board.Items[0].Owner != "pat" || board.Items[0].Workstream != "example" || board.Slices[0].Status != flow.SliceInReview {
		t.Fatal(board)
	}
	if out, code = e.adoptionCommand(prs, "adopt", "acme/app#12"); code != 0 || !strings.Contains(out, "already followed") {
		t.Fatal(code, out)
	}
	pr = adoptablePR()
	pr.Number = 13
	pr.HeadRepo = "other/app"
	prs[13] = pr
	if out, code = e.adoptionCommand(prs, "adopt", "acme/app#13"); code != 1 || !strings.Contains(out, "fork") {
		t.Fatal(code, out)
	}
	pr.HeadRepo = "acme/app"
	pr.State = github.PRMerged
	if out, code = e.adoptionCommand(prs, "adopt", "acme/app#13"); code != 1 || !strings.Contains(out, "only open PRs") {
		t.Fatal(code, out)
	}
	if out, code = e.adoptionCommand(prs, "adopt", "bad"); code != 2 {
		t.Fatal(code, out)
	}
}

func TestAdoptionCLIHelpAndWorkstreamFlags(t *testing.T) {
	e := newEnv(t)
	for _, want := range []string{"github adopt", "--adopt-repo", "--adopt-label"} {
		if out := e.ok("pat", "help"); !strings.Contains(out, want) {
			t.Fatal(out)
		}
	}
	e.ok("operator", "workstream", "set", "default", "--adopt-label", "adopt")
	if out := e.ok("pat", "workstream", "list"); !strings.Contains(out, "ADOPT LABEL") || !strings.Contains(out, "adopt") {
		t.Fatal(out)
	}
	if out, code := e.run("operator", "workstream", "set", "default", "--adopt-label", "other", "--review", "3"); code != 2 || !strings.Contains(out, "give one of") {
		t.Fatal(code, out)
	}
	e.ok("operator", "workstream", "set", "default", "--adopt-label", "")
	if out := e.ok("pat", "workstream", "list", "--json"); strings.Contains(out, "adopt_label") {
		t.Fatal(out)
	}
	if out, code := e.adoptionCommand(adoptionPRs{}, "poll", "--adopt-repo", "bad"); code != 2 || !strings.Contains(out, "--adopt-repo") {
		t.Fatal(code, out)
	}
}

func TestAdoptionCLIBranchOnlySourceDoesNotUseGH(t *testing.T) {
	e := newEnv(t)
	backlog := e.file("backlog.json", api.BacklogRequest{Items: []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat", PRs: []string{"acme/app#12"}}}})
	e.ok("pat", "backlog", "sync", backlog)
	t.Setenv("PATH", t.TempDir())
	if out, code := e.poll(branchPRs{}); code != 0 || strings.Contains(out, "recorded") {
		t.Fatal(code, out)
	}
	var out, notes bytes.Buffer
	code := cli.RunWithDeps(t.Context(), []string{"--server", "http://metronome.test", "github", "adopt", "acme/app#12"}, &out, &notes, cli.Deps{HTTP: e.http, GitHub: branchPRs{}})
	if code != 1 || !strings.Contains(notes.String(), "GitHub PR source is unavailable") {
		t.Fatal(code, out.String(), notes.String())
	}
}

func TestAdoptedTextBrief(t *testing.T) {
	e := newEnv(t)
	pr := adoptablePR()
	pr.HeadChecks = github.ChecksFailure
	if out, code := e.adoptionCommand(adoptionPRs{12: pr}, "adopt", "acme/app#12"); code != 0 {
		t.Fatal(code, out)
	}
	text := e.ok("sam", "next", "--runner", "example", "--slice", "I1.1")
	if !strings.Contains(text, "adopted:   PR acme/app#12 by pat on branch feature-x") || !strings.Contains(text, "bring it up to date with the branch's latest commits first, and ask if that is not clean") {
		t.Fatal(text)
	}
}

func TestGitHubPollAdoptsPlanItemWithItemCriteria(t *testing.T) {
	e := newEnv(t)
	e.intakeGitHubIssues(2, planIssueBody, linkedJSON, "--plan")
	pr := adoptablePR()
	pr.Labels = nil
	pr.HeadChecks = github.ChecksFailure
	if out, code := e.adoptionCommand(adoptionPRs{12: pr}, "poll"); code != 0 || !strings.Contains(out, "adopted as I1") {
		t.Fatal(code, out)
	}
	brief := decodeBrief(t, e.ok("sam", "next", "--runner", "example", "--slice", "I1.1", "--json"))
	want := []any{"CSV has headers", "Dates use ISO format"}
	if brief["claim"]["slice_id"] != "I1.1" || !reflect.DeepEqual(brief["slice"]["criteria"], want) || !reflect.DeepEqual(brief["item"]["criteria"], want) {
		t.Fatal(brief)
	}
	if slices := e.board().Slices; len(slices) != 1 || slices[0].ID != "I1.1" || !reflect.DeepEqual(slices[0].Criteria, []string{"CSV has headers", "Dates use ISO format"}) {
		t.Fatal(slices)
	}
}

func TestGitHubPollAdoptsLabelAndSource(t *testing.T) {
	e := newEnv(t)
	e.ok("pat", "workstream", "create", "example")
	e.ok("pat", "workstream", "set", "example", "--adopt-label", "metronome:adopt")
	if out := e.ok("pat", "workstream", "list", "--json"); !strings.Contains(out, `"adopt_label": "metronome:adopt"`) {
		t.Fatal(out)
	}
	pr := adoptablePR()
	prs := adoptionPRs{12: pr}
	if out, code := e.adoptionCommand(prs, "poll", "--adopt-repo", "acme/app"); code != 0 || !strings.Contains(out, "adopted as I1") || !strings.Contains(out, "ready-for-review") {
		t.Fatal(code, out)
	}
	if out, code := e.adoptionCommand(prs, "poll", "--adopt-repo", "acme/app"); code != 0 || strings.Contains(out, "recorded") {
		t.Fatal(code, out)
	}
	draft := adoptablePR()
	draft.Number = 13
	draft.Draft = true
	draft.HeadRef = "draft-x"
	draft.Labels = nil
	prs[13] = draft
	source := adoptablePR()
	source.Number = 14
	source.HeadRef = "source-x"
	source.Labels = nil
	prs[14] = source
	backlog := e.file("backlog.json", api.BacklogRequest{Items: []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "sam", PRs: []string{"acme/app#13", "acme/app#14"}}}})
	e.ok("sam", "backlog", "sync", backlog)
	if out, code := e.adoptionCommand(prs, "poll"); code != 0 || !strings.Contains(out, "acme/app#14 adopted as I2") {
		t.Fatal(code, out)
	}
	if board := e.board(); board.Slices[1].PR.Number != 14 || board.Slices[1].Status != flow.SliceInReview || board.Items[1].Owner != "sam" {
		t.Fatal(board)
	}
	source.Reviews = []github.Review{{ID: "review-1", Author: "sam", State: github.ReviewChangesRequested, CommitSHA: "abc", SubmittedAt: time.Now()}}
	if out, code := e.adoptionCommand(prs, "poll"); code != 0 || !strings.Contains(out, "changes requested") {
		t.Fatal(code, out)
	}
	text := e.ok("sam", "next", "--runner", "example", "--slice", "I2.1", "--json")
	if !strings.Contains(text, `"adopted": {`) || !strings.Contains(text, `"branch": "source-x"`) {
		t.Fatal(text)
	}
	e.ok("sam", "drop", "R1")
	source.HeadSHA = "def"
	source.HeadAuthor = "pat"
	if out, code := e.adoptionCommand(prs, "poll"); code != 0 || !strings.Contains(out, "fixed outside a run") {
		t.Fatal(code, out)
	}
	source.State = github.PRMerged
	source.MergedBy = "pat"
	if out, code := e.adoptionCommand(prs, "poll"); code != 0 || !strings.Contains(out, "merged by pat") {
		t.Fatal(code, out)
	}
	if board := e.board(); board.Items[1].Status != flow.ItemDone {
		t.Fatal(board.Items)
	}
}

func TestGitHubAdoptRefusesInvalidHeadMetadata(t *testing.T) {
	for _, head := range []string{"", "example/", "/app", "example/..", "example/app/extra"} {
		t.Run(head, func(t *testing.T) {
			cfg := operatedConfig()
			cfg.Forks = map[string]string{"acme/app": "example/app"}
			e := newEnvWithConfig(t, store.NewMemory(), nil, cfg)
			pr := adoptablePR()
			pr.HeadRepo, pr.CrossRepository = head, true
			before := e.board()
			out, code := e.adoptionCommand(adoptionPRs{12: pr}, "adopt", "acme/app#12")
			if code != 1 || !strings.Contains(out, "missing or invalid head repository") || !reflect.DeepEqual(e.board(), before) {
				t.Fatal(code, out, e.board())
			}
		})
	}
}

func TestSignedInGitHubAdoptDoesNotReportGitHubFacts(t *testing.T) {
	issuer := oidctest.New(t)
	for _, actor := range []string{"sam", "pat", "operator", "visitor", "lee"} {
		for _, checks := range []github.Checks{github.ChecksSuccess, github.ChecksFailure} {
			t.Run(actor+"/"+string(checks), func(t *testing.T) {
				cfg := operatedConfig()
				cfg.SignIn = true
				storage := store.NewMemory()
				engine, err := flow.NewEngine(t.Context(), cfg, storage, nil)
				if err != nil {
					t.Fatal(err)
				}
				seed := func(result flow.Result, err error) { mustWrite(t, result, err) }
				seed(engine.CreateWorkstream(t.Context(), "pat", "", "team", flow.PartialLimits{}))
				seed(engine.CreateWorkstream(t.Context(), "other-owner", "", "other", flow.PartialLimits{}))
				seed(engine.AddCollaborator(t.Context(), "pat", "", "team", "sam"))
				seed(engine.AddCollaborator(t.Context(), "other-owner", "", "other", "lee"))
				service := api.NewService(api.AuthOptions{Authenticator: oidc.Issuers{issuer.URL: {
					Keys: &oidc.KeySet{Issuer: issuer.URL}, Audience: "metronome", Mapping: oidc.Mapping{Claim: "preferred_username"},
				}}})
				service.Ready(engine, storage)
				server := httptest.NewServer(service)
				defer server.Close()
				token := oidctest.Sign(t, "RS256", "first", map[string]any{
					"iss": issuer.URL, "aud": "metronome", "exp": time.Now().Add(time.Hour).Unix(),
					"sub": actor + "-id", "preferred_username": actor,
				})
				var posts []string
				transport := server.Client().Transport
				client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if req.Method == http.MethodPost {
						posts = append(posts, req.URL.Path)
					}
					return transport.RoundTrip(req)
				})}
				pr := adoptablePR()
				pr.HeadChecks = checks
				deps := cli.Deps{HTTP: client, PullRequests: adoptionPRs{12: pr}, ConfigDir: t.TempDir(), Getenv: func(key string) string {
					if key == "METRONOME_TOKEN" {
						return token
					}
					return ""
				}}
				args := []string{"--server", server.URL, "--as", actor, "github", "adopt", "acme/app#12", "--workstream", "team"}
				var out, diagnostics bytes.Buffer
				before := engine.LastSeq()
				code := cli.RunWithDeps(t.Context(), args, &out, &diagnostics, deps)
				if !reflect.DeepEqual(posts, []string{"/v1/github/adopt"}) {
					t.Fatalf("adoption attempted other writes: %v; exit %d: %s", posts, code, diagnostics.String())
				}
				if actor == "visitor" || actor == "lee" {
					if code != 1 || !strings.Contains(diagnostics.String(), "forbidden") || engine.LastSeq() != before {
						t.Fatalf("unauthorized adoption: exit %d: %s", code, diagnostics.String())
					}
					return
				}
				if code != 0 || diagnostics.Len() != 0 || !strings.Contains(out.String(), "adopted as I1") || !strings.Contains(out.String(), "updated by the GitHub poller") {
					t.Fatalf("adoption: exit %d: %s %s", code, out.String(), diagnostics.String())
				}
				if events := engine.EventsAfter(before, 0); len(events) != 1 || events[0].Type != flow.EvPRAdopted {
					t.Fatal("adoption recorded unexpected events")
				}
				engine.View(func(st *flow.State) {
					sl := st.Slices["I1.1"]
					if sl == nil || sl.Workstream != "team" || sl.PR == nil || sl.PR.Number != 12 || sl.PR.ChecksRecorded {
						t.Fatal("adoption did not preserve the PR for subsequent polling")
					}
				})
				before = engine.LastSeq()
				posts, out, diagnostics = nil, bytes.Buffer{}, bytes.Buffer{}
				if code = cli.RunWithDeps(t.Context(), args, &out, &diagnostics, deps); code != 0 || engine.LastSeq() != before || !strings.Contains(out.String(), "already followed") || !reflect.DeepEqual(posts, []string{"/v1/github/adopt"}) {
					t.Fatalf("repeat adoption: exit %d, writes %v: %s %s", code, posts, out.String(), diagnostics.String())
				}
				if actor == "sam" || actor == "pat" {
					apiClient := api.Client{BaseURL: server.URL, Actor: actor, HTTP: client, Token: func(context.Context) (string, error) { return token, nil }}
					var result flow.Result
					err := apiClient.Post(t.Context(), "/v1/github/checks", "", api.GitHubRequest{SliceID: "I1.1", HeadSHA: pr.HeadSHA, Success: true}, &result)
					if status, ok := err.(*api.StatusError); !ok || status.Code != http.StatusForbidden || len(result.Events) != 0 || engine.LastSeq() != before {
						t.Fatalf("GitHub reporting gate changed: %v", err)
					}
				}
			})
		}
	}
}
