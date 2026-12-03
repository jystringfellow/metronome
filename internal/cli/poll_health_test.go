package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/supervise"
)

func TestPollHealthReportsRequiredChecksUnavailable(t *testing.T) {
	const notice = "required-check data unavailable for acme/app#7"
	for _, test := range []struct {
		name, summary  string
		activity, fail bool
	}{
		{name: "only unavailable", summary: "nothing new; " + notice},
		{name: "with activity", activity: true, summary: "recorded 1, 1 notes; " + notice},
		{name: "with independent error", fail: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			board := api.Board{Slices: []flow.Slice{{ID: "I1.1", Repo: "acme/app", Branch: "metronome/I1.1", Status: flow.SliceInReview,
				PR: &flow.PR{Repo: "acme/app", Number: 7, HeadSHA: "aaa", ChecksRecorded: !test.activity, ChecksGreen: !test.activity}}}}
			if test.fail {
				board.Slices = append(board.Slices, flow.Slice{ID: "I2.1", Repo: "acme/app", Branch: "metronome/I2.1", Status: flow.SlicePROpen})
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/board":
					_ = json.NewEncoder(w).Encode(board)
				case "/v1/github/checks":
					_ = json.NewEncoder(w).Encode(flow.Result{Events: []flow.Event{{}}})
				default:
					t.Errorf("unexpected API path: %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			gh := github.GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
				switch {
				case args[1] == "graphql":
					return []byte(`{"errors":[{}]}`), nil
				case slices.Contains(args, "metronome/I2.1"):
					return nil, errors.New(strings.Repeat("snapshot read failed. ", 30))
				default:
					return []byte(`[{"number":7,"headRefOid":"aaa","state":"OPEN","statusCheckRollup":[{"__typename":"StatusContext","context":"CI","state":"SUCCESS"}]}]`), nil
				}
			}}
			app := &app{out: io.Discard, errOut: io.Discard}
			poller := github.Poller{Client: &api.Client{BaseURL: server.URL, Actor: "github"}, Source: gh}
			health := supervise.NewHealth(time.Now, nil)
			supervise.Run(t.Context(), []supervise.Loop{{Name: "poll", Kind: "github", Every: time.Hour, Round: func(ctx context.Context) error {
				return app.pollOnce(ctx, poller)
			}}}, supervise.Options{Health: health, Wait: func(context.Context, time.Duration) error { return context.Canceled }})
			got := health.Snapshot().Loops[0]
			if test.fail {
				prefix := string([]rune(got.LastError)[:min(300, len([]rune(got.LastError)))])
				if got.State != "failing" || !strings.Contains(prefix, notice+"; first:") {
					t.Fatal(got)
				}
			} else if got.State != "healthy" || got.Summary != test.summary {
				t.Fatal(got)
			}
		})
	}
}
