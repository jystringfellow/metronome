package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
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
	beforeCreate             func()
	pr                       github.NewPR
	repo                     string
	state                    github.PRState
	createErr                error
	reads, defaults, creates int
}

func TestRunForkPR(t *testing.T) {
	for _, fork := range []string{"acme/app-fork", "example/app"} {
		for _, mode := range []string{"create", "open", "closed", "merged", "race", "failure", "lookup failure"} {
			t.Run(fork+"/"+mode, func(t *testing.T) {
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
					t.Fatalf("%s (want exit %d); creates=%d reads=%d (want %d/%d); output:\n%s", cli.DescribeChildExit(code), wantCode, creates, reads, wantCreates, wantReads, output.String())
				}
			})
		}
	}

}

type recordingForkPR struct{ *recordingPR }

func (source recordingForkPR) ForkPR(_ context.Context, repo, pushRepo, branch string, includeClosed bool, _ github.BranchPRScope) (*github.PullRequest, error) {
	if repo != "acme/app" || !strings.EqualFold(pushRepo, "example/app") || branch != "example" || !includeClosed {
		return nil, fmt.Errorf("unexpected fork lookup: %s %s %s %t", repo, pushRepo, branch, includeClosed)
	}
	return nil, nil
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
	if source.beforeCreate != nil {
		source.beforeCreate()
	}
	source.repo, source.pr = repo, pr
	source.creates++
	source.state = github.PROpen
	return 4, "https://example.com/pr/4", source.createErr
}

func TestRunPR(t *testing.T) {
	for _, mode := range []string{"create", "draft", "race", "already open", "closed", "merged", "create failure", "footer failure", "no branch", "command failure", "malformed replies"} {
		t.Run(mode, func(t *testing.T) {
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

func TestRunPRUsesFreshCriteriaWithoutChangingIssuedBrief(t *testing.T) {
	for _, mode := range []string{"upstream", "fork", "failed live brief", "failed fork live brief", "fork mismatched push repo", "fork omitted push repo", "fork case push repo", "upstream omitted push repo"} {
		t.Run(mode, func(t *testing.T) {
			failBrief := strings.Contains(mode, "failed")
			fork := strings.Contains(mode, "fork")
			identityMismatch := mode == "fork mismatched push repo" || mode == "fork omitted push repo"
			cfg := operatedConfig()
			if fork {
				cfg.Forks = map[string]string{"acme/app": "example/app"}
			}
			e := newEnvWithConfig(t, store.NewMemory(), nil, cfg)
			e.approvedItem(flow.BacklogItem{Ref: "ACME-1", Title: "Example", Owner: "pat", PredictedTier: intp(1)}, []flow.SliceSpec{{Title: "Example", Repo: "acme/app", Criteria: []string{"GET /export returns CSV"}}})
			source := new(recordingPR)
			deps := e.deps()
			deps.PROpener, deps.GitHub = source, source
			if fork {
				deps.GitHub = recordingForkPR{source}
			}
			briefLocation := filepath.Join(t.TempDir(), "brief-location")
			var issuedPath string
			var issuedBytes []byte
			checkIssued := func() {
				data, err := os.ReadFile(issuedPath)
				if err != nil || string(data) != string(issuedBytes) {
					t.Errorf("issued brief changed before PR creation: %v", err)
				}
			}
			source.beforeCreate = checkIssued
			transport := e.http.Transport
			freshReads := 0
			deps.HTTP = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/submit") {
					location, err := os.ReadFile(briefLocation)
					if err != nil {
						return nil, err
					}
					issuedPath = string(location)
					issuedBytes, err = os.ReadFile(issuedPath)
					if err != nil {
						return nil, err
					}
					e.ok("pat", "criteria", "revise", "I1.1", "--revision", "0", "--reason", "learned during execution", "--criterion", "current requirement")
				}
				if req.Method == http.MethodGet && req.URL.Path == "/v1/runs/R1/brief" {
					freshReads++
					checkIssued()
					if strings.HasPrefix(req.Header.Get("Authorization"), "Bearer mrt_") {
						t.Error("fresh PR brief used closed run credential")
					}
					if failBrief {
						return nil, errors.New("brief unavailable")
					}
				}
				response, err := transport.RoundTrip(req)
				if err != nil || req.Method != http.MethodGet || req.URL.Path != "/v1/runs/R1/brief" || !strings.Contains(mode, "push repo") {
					return response, err
				}
				defer response.Body.Close()
				var live map[string]any
				if err := json.NewDecoder(response.Body).Decode(&live); err != nil {
					return nil, err
				}
				slice := live["slice"].(map[string]any)
				switch mode {
				case "fork mismatched push repo":
					slice["push_repo"] = "other/app"
				case "fork omitted push repo", "upstream omitted push repo":
					delete(slice, "push_repo")
				case "fork case push repo":
					slice["push_repo"] = "Example/App"
				}
				data, err := json.Marshal(live)
				if err != nil {
					return nil, err
				}
				response.Body = io.NopCloser(bytes.NewReader(data))
				response.ContentLength = int64(len(data))
				return response, nil
			})}
			snapshot := filepath.Join(t.TempDir(), "issued.json")
			script := `printf %s "$METRONOME_BRIEF" > "` + briefLocation + `"; cp "$METRONOME_BRIEF" '` + snapshot + `'; printf example > "$METRONOME_BRANCH_FILE"`
			var output bytes.Buffer
			code := cli.RunWithDeps(t.Context(), as("laptop", "run", "--runner", "example", "--open-pr", "--", "sh", "-ec", script), &output, &output, deps)
			if freshReads != 1 {
				t.Fatal(freshReads, output.String())
			}
			if failBrief || identityMismatch {
				if code == 0 || source.creates != 0 {
					t.Fatal(code, source, output.String())
				}
				if identityMismatch && (!strings.Contains(output.String(), "live brief identity changed") || source.reads != 0 || source.defaults != 0) {
					t.Fatal("changed identity reached GitHub", source, output.String())
				}
			} else if code != 0 || source.creates != 1 || !strings.Contains(source.pr.Body, "current requirement") || !strings.Contains(source.pr.Body, "revision 1") {
				t.Fatal(code, source, output.String())
			}
			if !failBrief && !identityMismatch {
				wantHead, wantHeadRepo := "example", ""
				if fork {
					wantHead, wantHeadRepo = "example:example", "example/app"
				}
				if source.repo != "acme/app" || !strings.EqualFold(source.pr.Head, wantHead) || !strings.EqualFold(source.pr.HeadRepo, wantHeadRepo) {
					t.Fatal(source.repo, source.pr)
				}
			}
			data, err := os.ReadFile(snapshot)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(data, issuedBytes) || strings.Contains(string(data), "current requirement") || !strings.Contains(string(data), "GET /export returns CSV") || !strings.Contains(output.String(), "criteria changed since claim") {
				t.Fatal(string(data), output.String())
			}
		})
	}
}

func TestRunPRRefusesSubmitThenDrop(t *testing.T) {
	for _, fork := range []bool{false, true} {
		t.Run(fmt.Sprint(fork), func(t *testing.T) {
			cfg := operatedConfig()
			if fork {
				cfg.Forks = map[string]string{"acme/app": "example/app"}
			}
			e := newEnvWithConfig(t, store.NewMemory(), nil, cfg)
			e.approvedItem(flow.BacklogItem{Ref: "ACME-1", Title: "Example", Owner: "pat", PredictedTier: intp(1)}, []flow.SliceSpec{{Title: "Example", Repo: "acme/app"}})
			source := new(recordingPR)
			deps := e.deps()
			deps.PROpener, deps.GitHub = source, source
			if fork {
				deps.GitHub = recordingForkPR{source}
			}
			transport := e.http.Transport
			dropped := false
			deps.HTTP = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				response, err := transport.RoundTrip(req)
				if err == nil && req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/submit") && response.StatusCode == 200 {
					e.ok("pat", "slice", "drop", "I1.1", "--reason", "Refile")
					dropped = true
				}
				return response, err
			})}
			var output bytes.Buffer
			code := cli.RunWithDeps(t.Context(), as("laptop", "run", "--runner", "example", "--open-pr", "--", "sh", "-ec", `echo topic > "$METRONOME_BRANCH_FILE"`), &output, &output, deps)
			if !dropped || code != 1 || !strings.Contains(output.String(), "slice I1.1 is dropped") || source.reads != 0 || source.creates != 0 || source.defaults != 0 {
				t.Fatal(code, source, output.String())
			}
		})
	}
}
