package cli_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/store"
)

type recordingPR struct {
	pr                       github.NewPR
	repo                     string
	state                    github.PRState
	createErr                error
	reads, defaults, creates int
}

func TestRunForkPR(t *testing.T) {
	t.Parallel()
	for _, fork := range []string{"acme/app-fork", "example/app"} {
		for _, mode := range []string{"create", "open", "closed", "merged", "race", "failure", "lookup failure"} {
			t.Run(fork+"/"+mode, func(t *testing.T) {
				t.Parallel()
				cfg := operatedConfig()
				owner, name, _ := strings.Cut(fork, "/")
				cfg.Forks = map[string]string{"acme/app": fork}
				e := newEnvWithConfig(t, store.NewMemory(), nil, cfg)
				e.approvedItem(flow.BacklogItem{Ref: "ACME-1", Title: "Example", Owner: "pat", PredictedTier: intp(1)}, []flow.SliceSpec{{Title: "Example", Repo: "acme/app"}})
				creates, reads := 0, 0
				gh := github.GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
					switch {
					case slices.Equal(args, []string{"api", "--paginate", "repos/acme/app/pulls?head=" + owner + "%3Atopic&per_page=100&state=all"}):
						reads++
						if mode == "lookup failure" {
							return nil, errors.New("lookup unavailable")
						}
						other := `{"number":3,"state":"open","head":{"ref":"topic","repo":{"full_name":"acme/other"}}}`
						if mode == "create" || mode == "failure" || (mode == "race" && reads == 1) {
							return []byte("[" + other + "]"), nil
						}
						state := "open"
						if mode == "closed" || mode == "merged" {
							state = "closed"
						}
						return []byte(fmt.Sprintf(`[%s,{"number":4,"state":%q,"head":{"ref":"topic","repo":{"full_name":%q}}}]`, other, state, fork)), nil
					case len(args) == 7 && slices.Equal(args[:6], []string{"pr", "view", "4", "--repo", "acme/app", "--json"}):
						state := "OPEN"
						if mode == "closed" || mode == "merged" {
							state = strings.ToUpper(mode)
						}
						return []byte(fmt.Sprintf(`{"number":4,"state":%q,"headRefName":"topic","headRepository":{"name":%q},"headRepositoryOwner":{"login":%q},"isCrossRepository":true}`, state, name, owner)), nil
					case len(args) > 3 && slices.Equal(args[:4], []string{"api", "-X", "POST", "repos/acme/app/pulls"}):
						creates++
						if !slices.Contains(args, "head="+owner+":topic") || !slices.Contains(args, "head_repo="+fork) {
							t.Fatal(args)
						}
						if mode == "race" {
							return nil, errors.New("HTTP 422")
						}
						if mode == "failure" {
							return nil, errors.New("unavailable")
						}
						return []byte(`{"number":4,"html_url":"https://example.com/4"}`), nil
					default:
						t.Fatalf("unexpected GitHub call: %v", args)
						return nil, nil
					}
				}}
				deps := e.deps()
				deps.GitHub, deps.PROpener = gh, gh
				var output bytes.Buffer
				code := cli.RunWithDeps(t.Context(), as("laptop", "run", "--runner", "example", "--open-pr", "--pr-base", "trunk", "--", "sh", "-ec", `echo topic > "$METRONOME_BRANCH_FILE"`), &output, &output, deps)
				wantCode, wantCreates, wantReads := 0, 1, 1
				if mode == "closed" || mode == "merged" || mode == "failure" || mode == "lookup failure" {
					wantCode = 1
				}
				if mode == "open" || mode == "closed" || mode == "merged" || mode == "lookup failure" {
					wantCreates = 0
				}
				if mode == "race" {
					wantReads = 2
				}
				if code != wantCode || creates != wantCreates || reads != wantReads || (code != 0 && !strings.Contains(output.String(), owner+":topic")) {
					t.Fatal(code, creates, reads, output.String())
				}
			})
		}
	}

}

func (source *recordingPR) PRForBranch(context.Context, string, string) (*github.Snapshot, error) {
	source.reads++
	if source.state == "" {
		return nil, nil
	}
	return &github.Snapshot{Number: 4, State: source.state}, nil
}
func (source *recordingPR) DefaultBranch(context.Context, string) (string, error) {
	source.defaults++
	return "trunk", nil
}
func (source *recordingPR) CreatePR(_ context.Context, repo string, pr github.NewPR) (int, string, error) {
	source.repo, source.pr = repo, pr
	source.creates++
	source.state = github.PROpen
	return 4, "https://example.com/pr/4", source.createErr
}

func TestRunPR(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"create", "draft", "race", "already open", "closed", "merged", "create failure", "footer failure", "no branch", "command failure", "malformed replies"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			e := newBriefEnv(t)
			footer := "Written by example.\nReviewed by pat."
			e.ok("operator", "workstream", "set", "default", "--pr-footer", footer)
			source := new(recordingPR)
			deps := e.deps()
			deps.PROpener, deps.GitHub = source, source
			args := []string{"run", "--runner", "example", "--open-pr"}
			script := `printf '%s' 'summary @pat <!-- metronome:reply -->' > "$METRONOME_SUMMARY_FILE"; echo example > "$METRONOME_BRANCH_FILE"`
			want, creates, reads := 0, 1, 1
			switch mode {
			case "draft":
				args = append(args, "--draft", "--pr-base", "stable")
			case "race":
				source.createErr = github.ErrPRRejected
				reads = 2
			case "already open":
				source.state = github.PROpen
				creates = 0
			case "closed", "merged":
				source.state = github.PRState(strings.ToUpper(mode))
				creates, want = 0, 1
			case "create failure":
				source.createErr = errors.New("unavailable")
				want = 1
			case "footer failure":
				original := e.http.Transport
				deps.HTTP = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path == "/v1/workstreams" {
						return nil, errors.New("unavailable")
					}
					return original.RoundTrip(req)
				})}
				creates, reads, want = 0, 0, 1
			case "no branch":
				script = "true"
				creates, reads = 0, 0
			case "command failure":
				script = "exit 3"
				creates, reads, want = 0, 0, 3
			case "malformed replies":
				script += `; echo broken > "$METRONOME_REPLIES_FILE"`
				want = 1
			}
			var output bytes.Buffer
			code := cli.RunWithDeps(t.Context(), as("laptop", append(args, "--", "sh", "-ec", script)...), &output, &output, deps)
			if code != want || source.creates != creates || source.reads != reads {
				t.Fatalf("code %d, source %+v: %s", code, source, output.String())
			}
			if reads != 0 || mode == "footer failure" {
				assertRunClosed(e, flow.CloseSubmitted, "example")
			}
			if creates == 1 {
				base := "trunk"
				if mode == "draft" {
					base = "stable"
					if source.defaults != 0 {
						t.Fatal("read default branch")
					}
				}
				if source.pr.Head != "example" || source.pr.Base != base || source.pr.Draft != (mode == "draft") || source.repo != "acme/app" || source.pr.Title != "I1.1: API endpoint" || !strings.HasSuffix(source.pr.Body, "\n\n"+footer) || strings.Contains(source.pr.Body, "<!--") {
					t.Fatal(source.pr)
				}
				for _, text := range []string{"ACME-1", "Add export", "API endpoint", "GET /export returns CSV", "summary @pat"} {
					if !strings.Contains(source.pr.Body, text) {
						t.Fatal(source.pr.Body)
					}
				}
			}
			if mode == "create failure" || mode == "footer failure" {
				if !strings.Contains(output.String(), "open one for branch example in acme/app") {
					t.Fatal(output.String())
				}
			}
		})
	}
}

func TestRunPRFlagsBeforeClaim(t *testing.T) {
	t.Parallel()
	for _, opts := range [][]string{{"--draft"}, {"--pr-base", "trunk"}, {"--stage", "plan", "--open-pr"}, {"--open-pr"}} {
		e := newBriefEnv(t)
		deps := e.deps()
		deps.Getenv = func(key string) string {
			if key == "METRONOME_GITHUB_APP_ID" {
				return "broken"
			}
			return ""
		}
		var output bytes.Buffer
		args := append([]string{"run", "--runner", "example"}, opts...)
		if code := cli.RunWithDeps(t.Context(), append(args, "--", "true"), &output, &output, deps); code != 2 || len(e.board().Runs) != 0 {
			t.Fatal(code, output.String())
		}
	}
}

func TestRunNoPRAfterAskOrExpiry(t *testing.T) {
	for _, reason := range []string{flow.CloseFlagged, flow.CloseLeaseExpired} {
		t.Run(reason, func(t *testing.T) {
			clock := newRunClock()
			e := newBriefEnvWithClock(t, clock)
			deps := e.deps()
			source := new(recordingPR)
			deps.GitHub, deps.PROpener = source, source
			var output runOutputBuffer
			args := append([]string{"run", "--runner", "example", "--open-pr", "--"}, helper(t, "wait", filepath.Join(e.dir, "ready"), filepath.Join(e.dir, "go"), "branch", "example")...)
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			var code int
			go func() { defer close(done); code = cli.RunWithDeps(ctx, as("laptop", args...), &output, &output, deps) }()
			defer func() { cancel(); <-done }()
			waitFor(t, func() bool { return fileExists(filepath.Join(e.dir, "ready")) })
			want := 0
			if reason == flow.CloseFlagged {
				e.ok("pat", "ask", "--run", "R1", "--type", "answer", "--question", "Which format?")
			} else {
				clock.advance(flow.DefaultConfig().Lease + time.Second)
				e.ok("pat", "tick")
				want = 1
			}
			writeRemote(e, "go", "")
			<-done
			if code != want || source.reads != 0 || source.creates != 0 {
				t.Fatal(code, source, output.String())
			}
			assertRunClosed(e, reason, "")
		})
	}
}

func TestRemotePRUsesStatusSummary(t *testing.T) {
	t.Parallel()
	e := newBriefEnv(t)
	deps := e.deps()
	source := new(recordingPR)
	deps.PROpener, deps.GitHub = source, source
	task := e.file("task.json", map[string]any{"task": "example", "status": []string{"sh", "-ec", `echo remote-summary > "$METRONOME_SUMMARY_FILE"; echo example > "$METRONOME_BRANCH_FILE"; echo succeeded`}})
	var output bytes.Buffer
	code := cli.RunWithDeps(t.Context(), as("laptop", "run", "--runner", "example", "--open-pr", "--remote", "--poll", "1ms", "--", "cat", task), &output, &output, deps)
	if code != 0 || source.creates != 1 || !strings.Contains(source.pr.Body, "remote-summary") {
		t.Fatal(code, source.pr, output.String())
	}
}
