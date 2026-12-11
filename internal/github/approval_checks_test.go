package github_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/store"
)

const (
	gateBuildGreen     = `{"__typename":"CheckRun","name":"build","status":"COMPLETED","conclusion":"SUCCESS","startedAt":"2026-12-01T09:00:00Z","isRequired":true,"checkSuite":{"workflowRun":{"databaseId":1,"workflow":{"name":"CI"}}}}`
	gateApprovalCount  = `{"__typename":"StatusContext","context":"Approval count","state":"PENDING","createdAt":"2026-12-01T09:00:00Z","isRequired":true}`
	gateRequiredReview = `{"__typename":"StatusContext","context":"Required review","state":"PENDING","createdAt":"2026-12-01T09:00:00Z","isRequired":true}`
)

type approvalCheckSource struct {
	fakeGitHub
	checks []string
	seen   [][]string
}

func (source *approvalCheckSource) RequiredChecks(ctx context.Context, snap *github.Snapshot) error {
	source.seen = append(source.seen, slices.Clone(snap.ApprovalChecks))
	page := fmt.Sprintf(`{"data":{"repository":{"pullRequest":{"headRefOid":%q,"commits":{"nodes":[{"commit":{"oid":%q,"statusCheckRollup":{"contexts":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[%s]}}}}]}}}}}`,
		snap.HeadSHA, snap.HeadSHA, strings.Join(source.checks, ","))
	return github.GH{Run: func(context.Context, ...string) ([]byte, error) { return []byte(page), nil }}.RequiredChecks(ctx, snap)
}

func approvalChecksSetting(t *testing.T, eng *flow.Engine) {
	t.Helper()
	r, err := eng.SetReviewSettings(t.Context(), "operator", "", "default", flow.PartialReviewSettings{ApprovalChecks: new([]string{"Approval count", "Required review"})})
	must(t, r, err)
}

func pollApprovalChecks(t *testing.T, configured bool, build string) (flow.Slice, *flow.Engine) {
	t.Helper()
	eng, err := flow.NewEngine(t.Context(), operatedConfig(), store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	submittedSlice(t, eng)
	if configured {
		approvalChecksSetting(t, eng)
	}
	source := &approvalCheckSource{fakeGitHub: fakeGitHub{"acme/app metronome/I1.1": {Repo: "acme/app", Number: 7, HeadSHA: "aaa", State: github.PROpen,
		HeadChecks: github.ChecksPending, Mergeable: "MERGEABLE", MergeState: "BLOCKED"}}, checks: []string{gateApprovalCount, gateRequiredReview}}
	if build != "" {
		source.checks = append([]string{build}, source.checks...)
	}
	p := github.Poller{
		Client: &api.Client{BaseURL: "http://metronome.test", Actor: "github", HTTP: &http.Client{Transport: handlerTransport{api.Handler(eng)}}},
		Source: source, Reviews: settledReviews(&github.Snapshot{HeadSHA: "aaa"}),
	}
	for range 2 {
		res, err := p.Once(t.Context())
		if err != nil || len(res.Errors) > 0 {
			t.Fatal(err, res.Errors)
		}
	}
	want := []string(nil)
	if configured {
		want = []string{"Approval count", "Required review"}
	}
	if len(source.seen) == 0 || !slices.Equal(source.seen[0], want) {
		t.Fatalf("required-check read saw approval checks %q", source.seen)
	}
	return slice(t, eng), eng
}

func TestPollApprovalChecksMoveGreenHeadToReview(t *testing.T) {
	sl, eng := pollApprovalChecks(t, true, gateBuildGreen)
	if sl.Status != flow.SliceInReview || sl.PR == nil || !sl.PR.ChecksRecorded || !sl.PR.ChecksGreen {
		t.Fatalf("approval gates held the slice: %+v", sl)
	}
	recorded := false
	for _, ev := range eng.EventsAfter(0, 0) {
		if ev.Type == flow.EvChecksCompleted {
			var data struct {
				Success bool `json:"success"`
			}
			if err := json.Unmarshal(ev.Data, &data); err != nil || !data.Success {
				t.Fatal(string(ev.Data), err)
			}
			recorded = true
		}
	}
	if !recorded {
		t.Fatal("no checks_completed event")
	}
}

func TestPollApprovalChecksMoveOnlyGatesHeadToReview(t *testing.T) {
	sl, _ := pollApprovalChecks(t, true, "")
	if sl.Status != flow.SliceInReview || sl.PR == nil || !sl.PR.ChecksRecorded || !sl.PR.ChecksGreen {
		t.Fatalf("a head with only approval gates was held: %+v", sl)
	}
}

func TestPollWithoutApprovalChecksWaitsOnOnlyGatesHead(t *testing.T) {
	if sl, _ := pollApprovalChecks(t, false, ""); sl.Status != flow.SlicePROpen || sl.PR == nil || sl.PR.ChecksRecorded {
		t.Fatalf("pending required statuses recorded green: %+v", sl)
	}
}

func TestPollWithoutApprovalChecksWaitsOnApprovalGates(t *testing.T) {
	if sl, _ := pollApprovalChecks(t, false, gateBuildGreen); sl.Status != flow.SlicePROpen || sl.PR == nil || sl.PR.ChecksRecorded {
		t.Fatalf("pending required statuses recorded green: %+v", sl)
	}
}

func TestPollApprovalChecksKeepUnlistedFailuresRed(t *testing.T) {
	sl, _ := pollApprovalChecks(t, true, strings.Replace(gateBuildGreen, `"SUCCESS"`, `"FAILURE"`, 1))
	if sl.Status == flow.SliceInReview || sl.Resume != flow.ResumeChecksFailed || sl.FailedHead != "aaa" {
		t.Fatalf("failing unlisted check did not make the head red: %+v", sl)
	}
}

func TestPollAutoMergeWaitsOnApprovalChecks(t *testing.T) {
	for _, approved := range []bool{true, false} {
		t.Run(fmt.Sprintf("approved=%t", approved), func(t *testing.T) {
			f := prepareExecutionFixture(t, 1, false, false, 1)
			approvalChecksSetting(t, f.engine)
			green := func(check string) string { return strings.Replace(check, `"PENDING"`, `"SUCCESS"`, 1) }
			source := &approvalCheckSource{fakeGitHub: f.source, checks: []string{gateBuildGreen, green(gateApprovalCount), green(gateRequiredReview)}}
			f.poller.Source = source
			for range 3 {
				f.poll()
			}
			if f.view().AutoMergeHold == nil {
				t.Fatal("fixture lacks hold", f.view())
			}
			f.now = f.now.Add(time.Second)
			if !approved {
				source.checks = []string{gateBuildGreen, gateApprovalCount, green(gateRequiredReview)}
			}
			f.poll()
			if approved && f.merger.puts != 1 {
				t.Fatal("green approval gates blocked auto-merge", f.view())
			}
			if !approved && (f.merger.puts != 0 || f.view().Status == flow.SliceMerged) {
				t.Fatal("auto-merge ignored a pending approval gate", f.view())
			}
		})
	}
}
