package cli_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
)

func TestClaimGitHubLoginInputs(t *testing.T) {
	for _, mode := range []string{"next", "run", "dispatch", "profile", "mcp"} {
		for _, explicit := range []bool{false, true} {
			t.Run(mode+map[bool]string{true: "/explicit", false: "/environment"}[explicit], func(t *testing.T) {
				t.Setenv("METRONOME_GITHUB_LOGIN", "pat")
				e := newBriefEnv(t)
				want := "pat"
				if explicit && mode != "mcp" {
					want = "example-runner"
				}
				transport := e.http.Transport
				claims := 0
				e.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path == "/v1/claims" {
						claims++
						data, err := io.ReadAll(req.Body)
						if err != nil {
							t.Fatal(err)
						}
						req.Body = io.NopCloser(bytes.NewReader(data))
						var claim api.ClaimRequest
						if err := json.Unmarshal(data, &claim); err != nil || claim.GitHubLogin != want {
							t.Fatalf("claim=%s want=%s err=%v", data, want, err)
						}
					}
					return transport.RoundTrip(req)
				})
				flag := []string{}
				if explicit {
					flag = []string{"--github-login", "example-runner"}
				}
				switch mode {
				case "next":
					args := append([]string{"next", "--runner", "laptop"}, flag...)
					out := e.ok("laptop", args...)
					if !strings.Contains(out, "claimed slice") {
						t.Fatal(out)
					}
				case "run":
					args := append([]string{"run", "--runner", "laptop"}, flag...)
					args = append(args, "--", "sh", "-c", `printf '%s\n' topic > "$METRONOME_BRANCH_FILE"`)
					e.ok("laptop", args...)
				case "dispatch":
					args := append([]string{"dispatch", "--runner", "laptop", "--max-failures", "1"}, flag...)
					args = append(args, "--", "false")
					e.run("laptop", args...)
				case "profile":
					stage := map[string]any{"command": []string{"false"}, "max_failures": 1}
					if explicit {
						stage["github_login"] = "example-runner"
					}
					file := profileFile(e, map[string]any{"execute": stage})
					e.run("laptop", "dispatch", "--profile", file)
				case "mcp":
					peer := startMCP(t, e.deps(), mcpArgs("laptop", "--runner", "laptop")...)
					args := map[string]any{"slice": "I1.1"}
					if explicit {
						args["github_login"] = "sam"
						peer.fails("next_work", args, "github_login")
						if claims != 0 {
							t.Fatal("per-call login reached claims API")
						}
						delete(args, "github_login")
					}
					peer.ok("next_work", args, nil)
					peer.close()
				}
				if claims != 1 {
					t.Fatalf("claims=%d", claims)
				}
			})
		}
	}
}

func TestRunnerNotesInJSONAndTextBriefs(t *testing.T) {
	e := newBriefEnv(t)
	e.submittedBrief()
	e.ok("github", "github", "checks", "--slice", "I1.1", "--head", "abc123", "--success")
	e.ok("github", "github", "ready-for-review", "--slice", "I1.1")
	client := api.Client{BaseURL: e.serverURL(), Actor: "github", HTTP: e.http}
	req := api.GitHubRequest{SliceID: "I1.1", HeadSHA: "abc123", Trigger: "comments"}
	if err := json.Unmarshal([]byte(`{"comments":[{"kind":"thread","id":"T1","text":"Review question"}],"runner_notes":[{"kind":"conversation","id":"self","author":"pat","text":"Earlier explanation"}]}`), &req); err != nil {
		t.Fatal(err)
	}
	if err := client.Post(t.Context(), "/v1/github/review-rework", "", req, nil); err != nil {
		t.Fatal(err)
	}
	args := []string{"--request-id", "notes-brief", "next", "--runner", "laptop", "--slice", "I1.1"}
	text := e.ok("laptop", args...)
	if !strings.Contains(text, "runner's own notes") || !strings.Contains(text, "> Earlier explanation") {
		t.Fatal(text)
	}
	data := e.ok("laptop", append(args, "--json")...)
	var brief api.Brief
	if err := json.Unmarshal([]byte(data), &brief); err != nil || len(brief.History.RunnerNotes) != 1 || len(brief.History.ReviewComments) != 1 || brief.History.ReviewComments[0].ID != "T1" {
		t.Fatal(data, err)
	}
	file := e.file("reply.json", []map[string]any{{"comment": "self", "addressed": true, "note": "Already answered"}})
	if out, code := e.run("laptop", "submit", brief.Claim.RunID, "--branch", "metronome/I1.1", "--replies", file); code != 1 || !strings.Contains(out, "reply does not name a brief comment") {
		t.Fatal(out, code)
	}
}
