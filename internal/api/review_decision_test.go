package api_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestGitHubReviewDecisionRoutes(t *testing.T) {
	cfg := operatedConfig()
	cfg.ApprovalVerifier = boardApprovalVerifier{}
	eng, err := flow.NewEngine(t.Context(), cfg, store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	seedAutoMergeHold(t, eng, false)
	server := httptest.NewServer(api.Handler(eng))
	defer server.Close()
	client := api.Client{BaseURL: server.URL, Actor: "github", HTTP: server.Client()}
	req := api.GitHubRequest{SliceID: "I1.1", Repo: "example/app", Number: 1, HeadSHA: "head", ReviewDecision: new("REVIEW_REQUIRED")}
	eng.View(func(s *flow.State) { req.SliceVersion = s.Slices["I1.1"].Version })
	if err := client.Post(t.Context(), "/v1/github/approval-withdrawn", "withdraw", req, nil); err != nil {
		t.Fatal(err)
	}
	eng.View(func(s *flow.State) {
		sl := s.Slices[req.SliceID]
		if sl.Status != flow.SliceInReview || sl.PR.ApprovedSHA != "" || sl.AutoMergeHold != nil {
			t.Fatal("withdrawal retained approval or hold", sl)
		}
	})
	req.Approvals = []string{"pat"}
	if err := client.Post(t.Context(), "/v1/github/review-approvals", "partial", req, nil); err != nil {
		t.Fatal(err)
	}
	eng.View(func(s *flow.State) {
		if sl := s.Slices[req.SliceID]; len(sl.PR.Approvals) != 1 || sl.PR.ReviewDecision != "REVIEW_REQUIRED" {
			t.Fatal(sl.PR)
		}
	})
	req.By, req.AuthorType, req.AuthorCanWrite = "pat", "User", true
	if err := client.Post(t.Context(), "/v1/github/approved", "deny", req, nil); err == nil {
		t.Fatal("approved unsatisfied decision")
	} else if status, ok := err.(*api.StatusError); !ok || status.Code != http.StatusConflict {
		t.Fatal(err)
	}
	req.ReviewDecision = new("")
	if err := client.Post(t.Context(), "/v1/github/approved", "empty", req, nil); err != nil {
		t.Fatal("explicit empty approval refused", err)
	}
}
