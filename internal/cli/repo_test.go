package cli_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
)

func TestRepoRenameCLI(t *testing.T) {
	for _, asJSON := range []bool{false, true} {
		t.Run(map[bool]string{false: "text", true: "json"}[asJSON], func(t *testing.T) {
			e := newEnv(t)
			e.ok("operator", "backlog", "sync", e.file("backlog.json", api.BacklogRequest{Items: []flow.BacklogItem{{Ref: "acme/app#1", Title: "Work", Owner: "pat"}}}))
			original := e.http.Transport
			calls := 0
			e.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/v1/repos/rename" {
					calls++
					var body api.RepoRenameRequest
					copy, err := r.GetBody()
					if err != nil {
						t.Fatal(err)
					}
					defer copy.Close()
					if err := json.NewDecoder(copy).Decode(&body); err != nil {
						t.Fatal(err)
					}
					if r.Method != "POST" || calls <= 2 && r.Header.Get(api.HeaderRequestID) != "transfer" || body.From != "acme/app" || body.To != "beta/newapp" {
						t.Fatal(r, body)
					}
				}
				return original.RoundTrip(r)
			})
			args := []string{"--request-id", "transfer", "repo", "rename", "acme/app", "beta/newapp"}
			if asJSON {
				args = append(args, "--json")
			}
			for _, duplicate := range []bool{false, true} {
				text := e.ok("operator", args...)
				if asJSON {
					var result flow.Result
					if err := json.Unmarshal([]byte(text), &result); err != nil || result.Duplicate != duplicate || len(result.Events) != 1 || result.Events[0].Type != flow.EvRepoRenamed {
						t.Fatal(text, err)
					}
				} else if !strings.Contains(text, "repo_renamed") || strings.Contains(text, "already recorded") != duplicate {
					t.Fatal(text)
				}
			}
			if calls != 2 || e.board().Items[0].Ref != "beta/newapp#1" {
				t.Fatal(calls, e.board())
			}
			if text, code := e.run("operator", args[2:]...); code != 1 || !strings.Contains(text, "already renamed") {
				t.Fatal(text, code)
			}
		})
	}
}

func TestRepoRenameCLIUsage(t *testing.T) {
	e := newEnv(t)
	for _, args := range [][]string{
		{"repo"}, {"repo", "unknown"}, {"repo", "rename"}, {"repo", "rename", "acme/app"},
		{"repo", "rename", "acme/app", "beta/newapp", "extra"}, {"repo", "rename", "--unknown", "acme/app", "beta/newapp"},
	} {
		if text, code := e.run("operator", args...); code != 2 {
			t.Fatal(args, text, code)
		}
	}
	if text := e.ok("operator", "help"); !strings.Contains(text, "Repositories:\n  repo rename [--json] FROM TO") {
		t.Fatal("rename missing from help")
	}
}
