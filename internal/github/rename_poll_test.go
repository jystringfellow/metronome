package github_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/store"
)

type renameSnapshotSource struct {
	before func()
	repo   string
	snap   *github.Snapshot
}

func (s *renameSnapshotSource) PRForBranch(_ context.Context, repo, branch string) (*github.Snapshot, error) {
	if repo != s.repo {
		return nil, fmt.Errorf("unexpected repository %s", repo)
	}
	if s.before != nil {
		fn := s.before
		s.before = nil
		fn()
	}
	return s.snap, nil
}

func renameHTTP(t *testing.T, client *api.Client) {
	t.Helper()
	operator := *client
	operator.Actor = "operator"
	if err := operator.Post(t.Context(), "/v1/repos/rename", "transfer", api.RepoRenameRequest{From: "acme/app", To: "beta/newapp"}, nil); err != nil {
		t.Fatal(err)
	}
}

func TestRepoRenameInFlightPollAndIntake(t *testing.T) {
	for _, mode := range []string{"approved", "review hold", "incomplete reviews"} {
		t.Run(mode, func(t *testing.T) {
			storage := store.NewMemory()
			poll := newCommandPollWithStore(t, mode != "review hold", flow.PartialReviewSettings{}, storage)
			poll.handler = api.Handler(poll.engine)
			if mode == "review hold" {
				poll.startReviewHold()
			}
			if mode == "approved" {
				r, err := poll.engine.PRApproved(t.Context(), "github", "approve", "I1.1", "head-a", "rev")
				must(t, r, err)
				poll.snap.Reviews = []github.Review{{ID: "review", Author: "rev", State: github.ReviewApproved, CommitSHA: "head-a", SubmittedAt: poll.clock}}
				poll.poller.Reviews = snapshotVerdictReviews{poll.reviews, poll.snap}
			}
			if mode == "incomplete reviews" {
				pages := newReviewPages(t)
				pages.threads, pages.reviews = 2, 100
				poll.poller.Reviews = github.GH{Run: pages.run, ReviewPageBudget: 1}
			}
			issues := []github.Issue{
				{Number: 1, Title: "Example", Body: "Example work\n\nMetronome: ACME-1"},
				{Number: 2, Title: "Second", Body: "Second work\n\n## Acceptance criteria\n- Keep this criterion"},
				{Number: 3, Title: "Third", Body: "Third work\n\nAfter: #2"},
			}
			intake := func(repo string, ranks map[int]float64) {
				t.Helper()
				items, notes, err := github.IssueBacklogWithNotes(repo, "pat", issues, ranks, github.IssueOptions{Instance: "hosted", Linked: map[int][]string{1: {repo + "#7"}}})
				if err != nil || len(notes) != 0 {
					t.Fatal(notes, err)
				}
				if err := poll.poller.Client.Post(t.Context(), "/v1/backlog/intake", "", api.IntakeRequest{Workstream: "default", Items: &items}, nil); err != nil {
					t.Fatal(err)
				}
			}
			intake("acme/app", map[int]float64{2: 1, 3: 2})
			var before flow.Slice
			poll.engine.View(func(st *flow.State) { before = st.SliceView("I1.1") })
			seq := poll.engine.LastSeq()
			source := &renameSnapshotSource{repo: "acme/app", snap: poll.snap, before: func() { renameHTTP(t, poll.poller.Client) }}
			if mode == "incomplete reviews" {
				source.before = nil
				poll.before = func(req *http.Request) {
					if req.URL.Path == "/v1/github/review-read" {
						poll.before = nil
						renameHTTP(t, poll.poller.Client)
					}
				}
			}
			poll.poller.Source = source
			result, err := poll.poller.Once(t.Context())
			if err != nil || mode != "incomplete reviews" && len(result.Errors) != 0 {
				t.Fatal(result, err)
			}
			intake("acme/app", map[int]float64{2: 1, 3: 2})
			want := before
			want.Repo = "beta/newapp"
			want.PushRepo = "beta/newapp"
			want.PR.Repo = "beta/newapp"
			if want.ReviewHold != nil {
				want.ReviewHold.Repo = "beta/newapp"
			}
			assertSlice := func() {
				t.Helper()
				current := slice(t, poll.engine)
				if current.Repo != want.Repo || current.PushRepo != want.PushRepo || !reflect.DeepEqual(current.PR, want.PR) || current.Status != want.Status || current.HoldsExecute != want.HoldsExecute || !reflect.DeepEqual(current.ReviewHold, want.ReviewHold) || !reflect.DeepEqual(current.MergeHold, want.MergeHold) {
					t.Fatal(want, current)
				}
			}
			assertSlice()
			for _, ev := range poll.engine.EventsAfter(seq, 0) {
				if ev.Type != flow.EvRepoRenamed {
					t.Fatalf("stale poll/intake changed tracked state: %s %s", ev.Type, ev.Data)
				}
			}
			var board api.Board
			if err := poll.poller.Client.Get(t.Context(), "/v1/board", &board); err != nil {
				t.Fatal(err)
			}
			if len(board.Items) != 3 {
				t.Fatal("duplicate items", board.Items)
			}
			if mode == "incomplete reviews" && board.ReviewReads["I1.1"].Repo != "beta/newapp" {
				t.Fatal(board.ReviewReads, result)
			}
			cfg := operatedConfig()
			cfg.CriteriaSyncActor = "github"
			poll.engine, err = flow.NewEngine(t.Context(), cfg, storage, func() time.Time { return poll.clock })
			if err != nil {
				t.Fatal(err)
			}
			poll.handler = api.Handler(poll.engine)
			poll.snap.Repo = "beta/newapp"
			source.repo = "beta/newapp"
			rankJSON := `{"data":{"repositoryOwner":{"projectV2":{"field":{"__typename":"ProjectV2Field","dataType":"NUMBER"},"items":{"pageInfo":{"hasNextPage":false},"nodes":[{"content":{"__typename":"Issue","number":2,"repository":{"nameWithOwner":"beta/newapp"}},"fieldValueByName":{"__typename":"ProjectV2ItemFieldNumberValue","number":2}},{"content":{"__typename":"Issue","number":3,"repository":{"nameWithOwner":"beta/newapp"}},"fieldValueByName":{"__typename":"ProjectV2ItemFieldNumberValue","number":1}}]}}}}}`
			ranks, err := github.ParseProjectRanks("beta/newapp", []byte(rankJSON))
			if err != nil {
				t.Fatal(err)
			}
			intake("beta/newapp", ranks)
			seq = poll.engine.LastSeq()
			result, err = poll.poller.Once(t.Context())
			if err != nil || mode != "incomplete reviews" && len(result.Errors) != 0 {
				t.Fatal(result, err)
			}
			if err := poll.poller.Client.Get(t.Context(), "/v1/board", &board); err != nil {
				t.Fatal(err)
			}
			if len(board.Items) != 3 {
				t.Fatal(board.Items)
			}
			assertSlice()
			for _, ev := range poll.engine.EventsAfter(seq, 0) {
				t.Fatalf("restarted poll changed tracked state: %s %s", ev.Type, ev.Data)
			}
			if mode == "incomplete reviews" && (len(result.Errors) == 0 || board.ReviewReads["I1.1"].Repo != "beta/newapp") {
				t.Fatal(board.ReviewReads, result)
			}
			byRef := map[string]flow.Item{}
			for _, it := range board.Items {
				byRef[it.Ref] = it
			}
			if !reflect.DeepEqual(byRef["beta/newapp#2"].PlannedSlices[0].Criteria, []string{"Keep this criterion"}) || !reflect.DeepEqual(byRef["beta/newapp#3"].After, []string{"beta/newapp#2"}) {
				t.Fatal("authored criteria or dependency lost", byRef)
			}
			if byRef["beta/newapp#2"].ID != "I2" || byRef["beta/newapp#3"].ID != "I3" || byRef["beta/newapp#3"].Rank >= byRef["beta/newapp#2"].Rank {
				t.Fatal(byRef)
			}
		})
	}
}

func TestRepoRenameInFlightMergeHold(t *testing.T) {
	f := newMergeHoldPoll(t)
	f.snaps[1].MergeState = "DIRTY"
	f.run(t, "I2.1")
	before := f.view("I2.1")
	if before.MergeHold == nil {
		t.Fatal("fixture has no merge hold")
	}
	seq := f.engine.LastSeq()
	renamed := false
	f.board = func(_ *api.Board) {
		if !renamed {
			renamed = true
			renameHTTP(t, f.poller.Client)
		}
	}
	result := f.run(t, "")
	if len(result.Errors) != 0 {
		t.Fatal(result)
	}
	current := f.view("I2.1")
	want := *before.MergeHold
	want.Repo = "beta/newapp"
	if !reflect.DeepEqual(current.MergeHold, &want) || current.PR.ApprovedSHA != before.PR.ApprovedSHA || current.PR.Number != before.PR.Number {
		t.Fatal(before, current)
	}
	for _, ev := range f.engine.EventsAfter(seq, 0) {
		if ev.Type != flow.EvRepoRenamed {
			t.Fatal(ev.Type, string(ev.Data))
		}
	}
	keys := make([]string, 0, len(f.branch))
	for key := range f.branch {
		keys = append(keys, key)
	}
	for _, key := range keys {
		snap := f.branch[key]
		delete(f.branch, key)
		snap.Repo = "beta/newapp"
		f.branch[strings.Replace(key, "acme/app", "beta/newapp", 1)] = snap
	}
	seq = f.engine.LastSeq()
	result = f.run(t, "I2.1")
	if len(result.Errors) != 0 {
		t.Fatal(result)
	}
	current = f.view("I2.1")
	if current.Repo != "beta/newapp" || current.PR.Repo != "beta/newapp" || current.PR.HeadSHA != before.PR.HeadSHA || !current.PR.HeadSeenAt.Equal(before.PR.HeadSeenAt) || current.PR.ApprovedBy != before.PR.ApprovedBy || current.PR.ApprovedSHA != before.PR.ApprovedSHA || current.PR.Number != before.PR.Number || current.Status != before.Status || current.HoldsExecute != before.HoldsExecute || !reflect.DeepEqual(current.MergeHold, &want) || !reflect.DeepEqual(current.ReviewHold, before.ReviewHold) {
		t.Fatal(before, current)
	}
	for _, ev := range f.engine.EventsAfter(seq, 0) {
		t.Fatalf("destination poll changed tracked state: %s %s", ev.Type, ev.Data)
	}
}

func TestRepoRenameRestartedPublisher(t *testing.T) {
	cfg := operatedConfig()
	storage := store.NewMemory()
	eng, err := flow.NewEngine(t.Context(), cfg, storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &api.Client{BaseURL: "http://example.com", Actor: "operator", HTTP: api.LocalHTTP(api.Handler(eng))}
	items, _, err := github.IssueBacklogWithNotes("acme/app", "pat", []github.Issue{{Number: 1, Title: "Example", Body: "Example work"}}, nil, github.IssueOptions{Instance: "hosted"})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Post(t.Context(), "/v1/backlog/intake", "", api.IntakeRequest{Workstream: "default", Items: &items}, nil); err != nil {
		t.Fatal(err)
	}
	r, err := eng.StartPlan(t.Context(), "pat", "", "", "I1")
	must(t, r, err)
	r, err = eng.ApprovePlan(t.Context(), "pat", "", "I1", intp(1))
	must(t, r, err)
	r, err = eng.Claim(t.Context(), "runner", "", "runner", "", "I1.1")
	must(t, r, err)
	r, err = eng.Submit(t.Context(), "runner", "", "R1", "topic")
	must(t, r, err)
	r, err = eng.PROpened(t.Context(), "github", "", "I1.1", "acme/app", 7, "head")
	must(t, r, err)
	renameHTTP(t, client)
	eng, err = flow.NewEngine(t.Context(), cfg, storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	client.HTTP = api.LocalHTTP(api.Handler(eng))
	var batch api.PublishBatch
	if err := client.Get(t.Context(), "/v1/workstreams/default/publishers/project/batch?limit=100", &batch); err != nil || len(batch.Transitions) == 0 {
		t.Fatal(batch, err)
	}
	var input bytes.Buffer
	for _, record := range batch.Transitions {
		if record.Ref != "beta/newapp#1" {
			t.Fatal(record)
		}
		if err := json.NewEncoder(&input).Encode(record); err != nil {
			t.Fatal(err)
		}
	}
	calls := []string{}
	gh := github.GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
		text := strings.Join(args, " ")
		calls = append(calls, text)
		if strings.Contains(text, "acme/app") {
			t.Fatal("publisher used old repository", args)
		}
		switch {
		case strings.Contains(text, "ProjectV2SingleSelectField"):
			return []byte(`{"data":{"repositoryOwner":{"projectV2":{"id":"P1","field":{"__typename":"ProjectV2SingleSelectField","id":"F1","options":[{"id":"r","name":"Ready"},{"id":"p","name":"In progress"},{"id":"v","name":"In review"},{"id":"d","name":"Done"}]},"items":{"pageInfo":{"hasNextPage":false},"nodes":[{"id":"PV1","content":{"__typename":"Issue","number":1,"state":"OPEN","repository":{"nameWithOwner":"beta/newapp"},"labels":{"nodes":[]},"assignees":{"nodes":[]}},"fieldValueByName":{"name":"Ready"}}]}}}}}`), nil
		case strings.Contains(text, "updateProjectV2ItemFieldValue"):
			return []byte(`{"data":{"updateProjectV2ItemFieldValue":{"projectV2Item":{"id":"PV1"}}}}`), nil
		case strings.Contains(text, "--paginate") && strings.Contains(text, "/comments"):
			return []byte(`[]`), nil
		default:
			return []byte(`{}`), nil
		}
	}}
	statePath := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(statePath, []byte(`{"issues":{"acme/app#1":{"status":"In progress","assigned":"pat","linked":["acme/app#7"]}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	options := github.PublishOptions{Project: github.Project{Owner: "beta", Number: 3}, Field: "Status", Instance: "hosted", Assignee: "pat", Repo: "beta/newapp", StateFile: statePath, Mapping: github.DefaultMapping()}
	var out, notes bytes.Buffer
	if err := gh.Publish(t.Context(), options, bytes.NewReader(input.Bytes()), &out, &notes); err != nil || notes.Len() != 0 {
		t.Fatal(out.String(), notes.String(), err)
	}
	joined := strings.Join(calls, "\n")
	for _, want := range []string{"repos/beta/newapp/issues/1/assignees", "repos/beta/newapp/issues/1/comments", "https://github.com/beta/newapp/pull/7", "option=p"} {
		if !strings.Contains(joined, want) {
			t.Fatal("missing publisher operation", want, joined)
		}
	}
	var retained struct{ Issues map[string]json.RawMessage }
	data, err := os.ReadFile(statePath)
	if err != nil || json.Unmarshal(data, &retained) != nil || retained.Issues["acme/app#1"] == nil || retained.Issues["beta/newapp#1"] == nil {
		t.Fatal("publisher state was migrated or destination missing", err)
	}
	calls = nil
	if err := gh.Publish(t.Context(), options, bytes.NewReader(input.Bytes()), &out, &notes); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 || !strings.Contains(calls[0], "ProjectV2SingleSelectField") {
		t.Fatal("settled batch repeated writes", calls)
	}
}
