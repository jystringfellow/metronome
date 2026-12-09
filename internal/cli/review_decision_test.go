package cli_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGitHubReviewDecisionFlagPresence(t *testing.T) {
	for _, event := range []string{"approved", "rework-fixed"} {
		for _, decision := range []string{"omitted", "", "APPROVED", "REVIEW_REQUIRED"} {
			t.Run(event+"/"+decision, func(t *testing.T) {
				env := newEnv(t)
				var body map[string]json.RawMessage
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != "/v1/github/"+event {
						t.Error(r.URL.Path)
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"events":[]}`))
				}))
				defer server.Close()
				env.url, env.http = server.URL, server.Client()
				args := []string{"github", event, "--slice", "I1.1", "--head", "head"}
				if decision != "omitted" {
					args = append(args, "--review-decision", decision)
				}
				if output, code := env.run("github", args...); code != 0 {
					t.Fatal(output, code)
				}
				raw, present := body["review_decision"]
				if present != (decision != "omitted") {
					t.Fatal("lost flag presence", body)
				}
				if present {
					var value string
					if err := json.Unmarshal(raw, &value); err != nil || value != decision {
						t.Fatal(value, err)
					}
				}
			})
		}
	}
}
