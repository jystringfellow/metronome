package github

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
)

func decisionActivityJSON(field string) []byte {
	return []byte(fmt.Sprintf(`{"data":{"viewer":{"login":"poller"},"repository":{"pullRequest":{%s "headRefOid":"head","reviewThreads":{"totalCount":0,"nodes":[]},"comments":{"totalCount":0,"nodes":[]},"reviews":{"totalCount":0,"nodes":[]}}}}}`, field))
}

func TestActivityReviewDecisionPresence(t *testing.T) {
	for _, tc := range []struct {
		field, value     string
		unknown, invalid bool
	}{
		{``, "", true, false}, {`"reviewDecision":null,`, "", false, false}, {`"reviewDecision":"",`, "", false, false},
		{`"reviewDecision":"APPROVED",`, "APPROVED", false, false}, {`"reviewDecision":"REVIEW_REQUIRED",`, "REVIEW_REQUIRED", false, false},
		{`"reviewDecision":{},`, "", false, true}, {`"reviewDecision":42,`, "", false, true},
	} {
		t.Run(tc.field, func(t *testing.T) {
			a, err := ParseActivity(decisionActivityJSON(tc.field))
			if tc.invalid {
				if err == nil {
					t.Fatal("accepted invalid decision")
				}
				return
			}
			if err != nil || a.ReviewDecision != tc.value || a.ReviewDecisionUnknown != tc.unknown || a.Truncated != tc.unknown {
				t.Fatal(a, err)
			}
		})
	}
}

func TestCompleteSnapshotCannotBypassDecisionCoherence(t *testing.T) {
	for _, incomplete := range []bool{false, true} {
		for _, tc := range []struct {
			snapshot, activity               string
			snapshotUnknown, activityUnknown bool
			wantUnknown                      bool
		}{
			{"APPROVED", "APPROVED", false, false, false}, {"", "", false, false, false},
			{"APPROVED", "REVIEW_REQUIRED", false, false, true}, {"REVIEW_REQUIRED", "APPROVED", false, false, true},
			{"", "", true, false, true}, {"", "", false, true, true},
		} {
			t.Run(fmt.Sprint(incomplete, tc), func(t *testing.T) {
				snap := &Snapshot{HeadSHA: "head", State: PROpen, ReviewDecision: tc.snapshot, ReviewDecisionUnknown: tc.snapshotUnknown, ReviewsIncomplete: incomplete}
				read := &ActivityRead{stage: readFull, Activity: &Activity{HeadSHA: "head", Viewer: "poller", ReviewDecision: tc.activity, ReviewDecisionUnknown: tc.activityUnknown}}
				coverage := &reviewCoverage{}
				(Poller{}).completeReviews(context.Background(), snap, read, coverage)
				if snap.ReviewDecisionUnknown != tc.wantUnknown || (tc.wantUnknown && len(coverage.snapshot) == 0) || (!tc.wantUnknown && snap.ReviewsIncomplete) {
					t.Fatal(snap, coverage)
				}
				ready, _ := ReviewActivityComplete(snap, read)
				if (ready.Readiness == ReadinessUnknown) != tc.wantUnknown {
					t.Fatal(ready)
				}
			})
		}
	}
}

func TestLiveApprovalReviewDecision(t *testing.T) {
	for _, decision := range []string{"", "APPROVED", "REVIEW_REQUIRED", "CHANGES_REQUESTED", "FUTURE", "omitted"} {
		t.Run(decision, func(t *testing.T) {
			activity, err := ParseActivity(decisionActivityJSON(`"reviewDecision":null,`))
			if err != nil {
				t.Fatal(err)
			}
			activity.ReviewDecision = decision
			if decision == "omitted" {
				activity.ReviewDecision, activity.ReviewDecisionUnknown = "", true
			}
			activity.ReviewBodies = []ReviewBody{{Comment: Comment{ID: "approval", Author: Author{Login: "rev", Person: true}}, State: ReviewApproved, CommitSHA: "head"}}
			source := decisionReviewSource{activity: activity}
			scope := flow.ApprovalScope{By: "rev", Slice: flow.Slice{PR: &flow.PR{HeadSHA: "head"}}, Merge: flow.DefaultMergeSettings(), Review: flow.DefaultReviewSettings()}
			_, err = (LiveReviews{Source: source}).VerifyApproval(context.Background(), scope)
			if decision == "omitted" {
				if !errors.Is(err, ErrIncompleteActivity) {
					t.Fatal(err)
				}
			} else if decision != "" && decision != "APPROVED" {
				if !errors.Is(err, flow.ErrApprovalDenied) {
					t.Fatal(err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}

type decisionReviewSource struct {
	GH
	activity *Activity
}

func (s decisionReviewSource) Activity(context.Context, string, int) (*Activity, error) {
	return s.activity, nil
}
func (s decisionReviewSource) CanWrite(context.Context, string, string) (bool, error) {
	return true, nil
}

func TestSnapshotToFirstActivityPageDecisionDisagreement(t *testing.T) {
	for _, decision := range []string{"", "APPROVED", "REVIEW_REQUIRED", "omitted"} {
		for _, multi := range []bool{false, true} {
			if multi && decision == "REVIEW_REQUIRED" {
				continue
			}
			for _, want := range []readStage{readFirst, readFull} {
				t.Run(fmt.Sprintf("%s/multipage=%t/stage=%d", decision, multi, want), func(t *testing.T) {
					calls := 0
					field := fmt.Sprintf(`"reviewDecision":%q,`, decision)
					if decision == "omitted" {
						field = ""
					}
					data := decisionActivityJSON(field)
					if multi {
						data = []byte(strings.Replace(string(data), `"reviews":{"totalCount":0,"nodes":[]}`, `"reviews":{"totalCount":1,"nodes":[],"pageInfo":{"hasNextPage":true,"endCursor":"next"}}`, 1))
					}
					gh := GH{Run: func(context.Context, ...string) ([]byte, error) { calls++; return data, nil }}
					snap := &Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "head", ReviewDecision: "REVIEW_REQUIRED"}
					var read ActivityRead
					(Poller{Reviews: gh}).readActivity(context.Background(), snap, &read, want)
					mismatch := decision != "REVIEW_REQUIRED"
					if read.Truncated != mismatch || calls != 1 || read.Activity.ReviewDecisionUnknown != mismatch || read.stage != readFull {
						t.Fatal(read, calls)
					}
					if mismatch {
						if len(read.Activity.Gaps) == 0 {
							t.Fatal("missing mismatch gaps")
						}
						for _, gap := range read.Activity.Gaps {
							if gap.Reason != "review decision omitted or differs from snapshot" {
								t.Fatal("lost snapshot disagreement reason", gap)
							}
						}
						coverage := &reviewCoverage{}
						(Poller{}).completeReviews(context.Background(), snap, &read, coverage)
						if !snap.ReviewDecisionUnknown || len(coverage.snapshot) == 0 {
							t.Fatal("first-page disagreement bypassed completion check", snap, coverage)
						}
					}
				})
			}
		}
	}
}

func TestPartialApprovalActionString(t *testing.T) {
	for _, decision := range []*string{nil, new("REVIEW_REQUIRED"), new("CHANGES_REQUESTED")} {
		action := Action{Event: "review-approvals", Request: api.GitHubRequest{SliceID: "I1.1", Approvals: []string{"rev"}, ReviewDecision: decision}}
		value := "unknown"
		if decision != nil {
			value = *decision
		}
		if got, want := action.String(), "I1.1 recorded 1 eligible approvals; GitHub review decision "+value; got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
}

func TestSnapshotToReviewListerDecisionCoherence(t *testing.T) {
	for _, decision := range []string{"APPROVED", "REVIEW_REQUIRED", "omitted", "empty", "null"} {
		t.Run(decision, func(t *testing.T) {
			field := fmt.Sprintf(`"reviewDecision":%q,`, decision)
			if decision == "omitted" {
				field = ""
			}
			if decision == "empty" {
				field = `"reviewDecision":"",`
			}
			if decision == "null" {
				field = `"reviewDecision":null,`
			}
			gh := GH{Run: func(context.Context, ...string) ([]byte, error) { return decisionActivityJSON(field), nil }}
			snap := &Snapshot{Repo: "acme/app", Number: 7, HeadSHA: "head", ReviewDecision: "APPROVED", ReviewsIncomplete: true}
			if decision == "empty" || decision == "null" {
				snap.ReviewDecision = ""
			}
			coverage := &reviewCoverage{}
			(Poller{Source: gh}).completeReviews(context.Background(), snap, &ActivityRead{}, coverage)
			mismatch := decision == "REVIEW_REQUIRED" || decision == "omitted"
			if snap.ReviewsIncomplete != mismatch || (len(coverage.snapshot) > 0) != mismatch {
				t.Fatal(snap, coverage)
			}
		})
	}
}

func TestReconcileUnknownReviewDecisionHoldsOpenPR(t *testing.T) {
	for _, phase := range []reconcilePhase{phaseAll, phaseLifecycle, phaseVerdicts} {
		for _, status := range []flow.SliceStatus{flow.SlicePROpen, flow.SliceInReview, flow.SliceApproved, flow.SliceQueued, flow.SliceStalled} {
			for _, decision := range []string{"", "APPROVED", "REVIEW_REQUIRED"} {
				t.Run(fmt.Sprintf("%d/%s/%s", phase, status, decision), func(t *testing.T) {
					sl := inReview("head")
					sl.Status = status
					if status == flow.SlicePROpen {
						sl.PR.ChecksRecorded, sl.PR.ChecksGreen = false, false
					}
					if status != flow.SliceInReview && status != flow.SlicePROpen {
						sl.PR.ApprovedSHA, sl.PR.ApprovedBy, sl.PR.ApprovedKind = "head", "rev", "human"
					}
					if status == flow.SliceQueued || status == flow.SliceStalled {
						sl.Rework, sl.PR.ChecksGreen = true, false
						sl.ReworkReason, sl.FailedHead, sl.ReworkEvent = flow.ResumeChecksFailedAfterApproval, "head", "rework-event"
					}
					before := sl
					beforePR := *sl.PR
					snap := open("head", ChecksSuccess, review("approval", "rev", ReviewApproved, "head", 1))
					snap.Mergeable, snap.MergeState = "MERGEABLE", "CLEAN"
					snap.ReviewDecision, snap.ReviewDecisionUnknown = decision, true
					actions, notes := reconcileInPhase(sl, snap, flow.DefaultMergeSettings(), flow.DefaultReviewSettings(), false, phase)
					if len(actions) != 0 || !reflect.DeepEqual(sl, before) || !reflect.DeepEqual(*sl.PR, beforePR) {
						t.Fatal("unknown decision changed approval or emitted commands", sl, actions)
					}
					wantNotes := []string{"I1.1 acme/app#7: GitHub review decision unavailable; open-PR reports held, retrying next round"}
					if !reflect.DeepEqual(notes, wantNotes) {
						t.Fatalf("got hold notes %v, want %v", notes, wantNotes)
					}
				})
			}
		}
	}
}
