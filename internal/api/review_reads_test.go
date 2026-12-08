package api_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/supervise"
)

const reviewReadPath = "/v1/github/review-read"

func TestReviewReadDroppedSlice(t *testing.T) {
	eng, _ := humanReviewFixture(t)
	svc := api.NewService()
	svc.Ready(eng, nil)
	client := &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: api.LocalHTTP(svc)}
	req := reviewReadRequest(getReviewReadBoard(t, client).Slices[0])
	req.Parts = []api.ReviewReadPart{{Part: "activity.comments", Read: 1, Total: 2, Reason: "not reached", ObservedAt: req.HeadSeenAt}}
	if err := client.Post(t.Context(), reviewReadPath, "before", req, nil); err != nil {
		t.Fatal(err)
	}
	if len(getReviewReadBoard(t, client).ReviewReads) != 1 {
		t.Fatal("missing incomplete note")
	}
	boardRequireResult(t)(eng.DropSlice(t.Context(), "pat", "drop", req.SliceID, ""))
	if len(getReviewReadBoard(t, client).ReviewReads) != 0 {
		t.Fatal("dropped slice still has a review note")
	}
	before := eng.LastSeq()
	err := client.Post(t.Context(), reviewReadPath, "after", req, nil)
	var status *api.StatusError
	if !errors.As(err, &status) || status.Code != http.StatusConflict || flow.CodeOf(err) != flow.CodeConflict || eng.LastSeq() != before {
		t.Fatal(err, eng.LastSeq())
	}
}

func getReviewReadBoard(t *testing.T, client *api.Client) api.Board {
	t.Helper()
	var board api.Board
	if err := client.Get(t.Context(), "/v1/board", &board); err != nil {
		t.Fatal(err)
	}
	return board
}

func reviewReadRequest(sl flow.Slice) api.ReviewReadRequest {
	return api.ReviewReadRequest{SliceID: sl.ID, Repo: sl.PR.Repo, Number: sl.PR.Number, HeadSHA: sl.PR.HeadSHA, HeadSeenAt: sl.PR.HeadSeenAt}
}

func TestReviewReadOrdering(t *testing.T) {
	eng, _ := humanReviewFixture(t)
	health := supervise.NewHealth(nil, nil)
	health.Register([]supervise.Loop{{Name: "github", Kind: "poll", Every: time.Minute}})
	svc := api.NewService()
	svc.Health(health)
	svc.Ready(eng, nil)
	client := &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: api.LocalHTTP(svc)}
	board := getReviewReadBoard(t, client)
	req := reviewReadRequest(board.Slices[0])
	base := req.HeadSeenAt
	const first, second = "activity.comments", "activity.reviews"
	gap := func(name string, age time.Duration) api.ReviewReadPart {
		return api.ReviewReadPart{Part: name, Read: 100, Total: 250, Reason: "not reached", ObservedAt: base.Add(age)}
	}
	complete := func(name string, age time.Duration) api.ReviewReadPart {
		return api.ReviewReadPart{Part: name, Complete: true, ObservedAt: base.Add(age)}
	}
	post := func(report api.ReviewReadRequest, want flow.ErrorCode) {
		t.Helper()
		var result flow.Result
		err := client.Post(t.Context(), reviewReadPath, "review-read", report, &result)
		if (want == "" && err != nil) || (want != "" && flow.CodeOf(err) != want) || len(result.Events) != 0 {
			t.Fatalf("post: %v, want %q and no events, got %+v", err, want, result)
		}
	}
	check := func(want ...api.ReviewReadPart) {
		t.Helper()
		reads := getReviewReadBoard(t, client).ReviewReads
		note, exists := reads[req.SliceID]
		if reads == nil || exists != (len(want) != 0) || !slices.EqualFunc(note.Parts, want, func(left, right api.ReviewReadPart) bool {
			return left.ObservedAt.Equal(right.ObservedAt) && left.Part == right.Part && left.Read == right.Read && left.Total == right.Total && left.Reason == right.Reason && !left.Complete
		}) {
			t.Fatalf("got %+v, want %+v", reads, want)
		}
	}
	var raw json.RawMessage
	if err := client.Get(t.Context(), "/v1/board", &raw); err != nil || !strings.Contains(string(raw), `"review_reads":{}`) {
		t.Fatal(string(raw), err)
	}
	boardRequireResult(t)(eng.RaiseFlag(t.Context(), "pat", "", flow.Subject{Kind: flow.SubjectSlice, ID: req.SliceID}, flow.AskAnswer, "Ready?", "pat"))
	board = getReviewReadBoard(t, client)
	readState := func() ([]flow.Event, []flow.Flag) {
		t.Helper()
		var events []flow.Event
		var inbox []flow.Flag
		for _, query := range []struct {
			path string
			out  any
		}{{"/v1/events", &events}, {"/v1/inbox/pat", &inbox}} {
			if err := client.Get(t.Context(), query.path, query.out); err != nil {
				t.Fatal(err)
			}
		}
		return events, inbox
	}
	events, inbox := readState()
	seq := eng.LastSeq()
	for _, step := range []struct {
		part api.ReviewReadPart
		want []api.ReviewReadPart
	}{
		{gap(first, 1), []api.ReviewReadPart{gap(first, 1)}},
		{gap(second, 0), []api.ReviewReadPart{gap(first, 1), gap(second, 0)}},
		{complete(second, 2), []api.ReviewReadPart{gap(first, 1)}},
		{complete(first, 2), nil},
		{gap(first, 1), nil},
		{gap(second, 3), []api.ReviewReadPart{gap(second, 3)}},
		{gap(first, 3), []api.ReviewReadPart{gap(first, 3), gap(second, 3)}},
		{complete(first, 4), []api.ReviewReadPart{gap(second, 3)}},
		{complete(second, 4), nil},
		{gap(first, 5), []api.ReviewReadPart{gap(first, 5)}},
		{complete(first, 6), nil},
		{gap(first, 7), []api.ReviewReadPart{gap(first, 7)}},
	} {
		req.Parts = []api.ReviewReadPart{step.part}
		post(req, "")
		check(step.want...)
	}
	for _, change := range []func(*api.ReviewReadRequest){
		func(report *api.ReviewReadRequest) { report.Repo = "acme/other" },
		func(report *api.ReviewReadRequest) { report.Number++ },
		func(report *api.ReviewReadRequest) { report.HeadSHA = "stale" },
		func(report *api.ReviewReadRequest) { report.HeadSeenAt = base.Add(-time.Second) },
	} {
		wrong := req
		wrong.Parts = []api.ReviewReadPart{complete(first, 8)}
		change(&wrong)
		post(wrong, flow.CodeConflict)
		check(gap(first, 7))
	}
	after := getReviewReadBoard(t, client)
	after.ReviewReads = board.ReviewReads
	newEvents, newInbox := readState()
	if eng.LastSeq() != seq || !reflect.DeepEqual(board, after) || !reflect.DeepEqual(events, newEvents) || !reflect.DeepEqual(inbox, newInbox) {
		t.Fatal("a review-read post changed tracked state, events, asks, or loop health")
	}
	ok := boardRequireResult(t)
	ok(eng.PROpened(t.Context(), "github", "away", req.SliceID, req.Repo, req.Number, "head-b"))
	check()
	ok(eng.PROpened(t.Context(), "github", "back", req.SliceID, req.Repo, req.Number, req.HeadSHA))
	check()
	post(req, flow.CodeConflict)
	check()
	current := reviewReadRequest(getReviewReadBoard(t, client).Slices[0])
	current.Parts = req.Parts
	post(current, "")
	check(gap(first, 7))
	ok(eng.PRMerged(t.Context(), "github", "merged", req.SliceID, "pat"))
	check()
	post(current, flow.CodeConflict)
}

func TestReviewReadValidationAndBootstrap(t *testing.T) {
	eng, _ := humanReviewFixture(t)
	svc := api.NewService()
	svc.Bootstrap(eng, nil)
	client := &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: api.LocalHTTP(svc)}
	req := reviewReadRequest(getReviewReadBoard(t, client).Slices[0])
	part := api.ReviewReadPart{Part: "activity.reviews", Total: -1, Reason: "not reached", ObservedAt: req.HeadSeenAt}
	req.Parts = []api.ReviewReadPart{part}
	post := func(report any, want int) {
		t.Helper()
		err := client.Post(t.Context(), reviewReadPath, "review-read", report, nil)
		status, rejected := err.(*api.StatusError)
		if (want == http.StatusOK && err != nil) || (want != http.StatusOK && (!rejected || status.Code != want)) {
			t.Fatalf("got %v, want HTTP %d", err, want)
		}
	}
	post(map[string]any{"unexpected": true}, http.StatusBadRequest)
	for _, change := range []func(*api.ReviewReadPart){
		func(value *api.ReviewReadPart) { value.Part = "unknown" },
		func(value *api.ReviewReadPart) { value.Threads = 1 },
		func(value *api.ReviewReadPart) { value.Complete, value.Total = true, 0 },
		func(value *api.ReviewReadPart) { value.ObservedAt = time.Time{} },
		func(value *api.ReviewReadPart) { value.Reason = "ghp_" + strings.Repeat("x", 36) },
		func(value *api.ReviewReadPart) { value.Reason = "mrt_R1_" + strings.Repeat("x", 43) },
	} {
		invalid := req
		value := part
		change(&value)
		invalid.Parts = []api.ReviewReadPart{value}
		post(invalid, http.StatusBadRequest)
	}
	duplicate := req
	duplicate.Parts = []api.ReviewReadPart{part, part}
	post(duplicate, http.StatusBadRequest)
	post(req, http.StatusOK)
	svc.Ready(eng, nil)
	if board := getReviewReadBoard(t, client); len(board.ReviewReads[req.SliceID].Parts) != 1 {
		t.Fatal(board.ReviewReads)
	}
	client.HTTP = api.LocalHTTP(api.Handler(eng))
	if board := getReviewReadBoard(t, client); len(board.ReviewReads) != 0 {
		t.Fatal("new handler retained process-local notes", board.ReviewReads)
	}
}

func TestBoardCacheVisibleReviewReadUpdates(t *testing.T) {
	eng, _ := humanReviewFixture(t)
	svc := api.NewService()
	svc.Ready(eng, nil)
	client := &api.Client{BaseURL: "http://example.com", Actor: "github", HTTP: api.LocalHTTP(svc)}
	req := reviewReadRequest(getReviewReadBoard(t, client).Slices[0])
	get := func(tag string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "/v1/board", nil)
		r.Header.Set("If-None-Match", tag)
		res := httptest.NewRecorder()
		svc.ServeHTTP(res, r)
		return res
	}
	tag := get("").Header().Get("ETag")
	seq := eng.LastSeq()
	builds, _ := api.BoardCacheCounts(svc)
	partial := api.ReviewReadPart{Part: "activity.comments", Read: 1, Total: 3, Reason: "not reached", ObservedAt: req.HeadSeenAt}
	for _, step := range []struct {
		part             api.ReviewReadPart
		changed, visible bool
	}{
		{partial, true, true}, {partial, false, true},
		{api.ReviewReadPart{Part: "snapshot.reviews", Complete: true, ObservedAt: req.HeadSeenAt}, false, true},
		{api.ReviewReadPart{Part: "activity.comments", Read: 2, Total: 3, Reason: "not reached", ObservedAt: req.HeadSeenAt.Add(time.Second)}, true, true},
		{partial, false, true},
		{api.ReviewReadPart{Part: "activity.comments", Complete: true, ObservedAt: req.HeadSeenAt.Add(2 * time.Second)}, true, false},
		{api.ReviewReadPart{Part: "activity.comments", Complete: true, ObservedAt: req.HeadSeenAt.Add(3 * time.Second)}, false, false},
		{api.ReviewReadPart{Part: "activity.comments", Read: 2, Total: 3, Reason: "not reached", ObservedAt: req.HeadSeenAt.Add(4 * time.Second)}, true, true},
	} {
		req.Parts = []api.ReviewReadPart{step.part}
		if err := client.Post(t.Context(), reviewReadPath, "review-read", req, nil); err != nil {
			t.Fatal(err)
		}
		response := get(tag)
		if step.changed {
			builds++
			if response.Code != 200 || response.Header().Get("ETag") == tag {
				t.Fatal("visible review-read did not invalidate")
			}
			var board api.Board
			if err := json.Unmarshal(response.Body.Bytes(), &board); err != nil {
				t.Fatal(err)
			}
			_, visible := board.ReviewReads[req.SliceID]
			if visible != step.visible {
				t.Fatalf("review-read visibility = %v", visible)
			}
			if visible && !board.ReviewReads[req.SliceID].Parts[0].ObservedAt.Equal(step.part.ObservedAt) {
				t.Fatal("cached old observation")
			}
			tag = response.Header().Get("ETag")
		} else if response.Code != 304 || response.Body.Len() != 0 {
			t.Fatal("no-op invalidated", response.Code)
		}
		if got, serialized := api.BoardCacheCounts(svc); got != builds || serialized != builds {
			t.Fatalf("build/serialize %d/%d want %d", got, serialized, builds)
		}
		if eng.LastSeq() != seq {
			t.Fatal("review-read wrote an event")
		}
	}
	// In-memory notes disappear on a fresh service even at the same log position.
	svc = api.NewService()
	svc.Ready(eng, nil)
	replaced := get(tag)
	var board api.Board
	if replaced.Code != 200 || replaced.Header().Get("ETag") == tag || json.Unmarshal(replaced.Body.Bytes(), &board) != nil || len(board.ReviewReads) != 0 || eng.LastSeq() != seq {
		t.Fatal("service replacement reused a review-read validator")
	}
}
