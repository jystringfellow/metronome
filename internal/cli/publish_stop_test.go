package cli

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

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/supervise"
)

// The helper exercises the real CLI exit status across the subprocess boundary.
// All GitHub responses are local fixtures; no external requests are made.
func TestClaimPublisherChild(t *testing.T) {
	dir := os.Getenv("EXAMPLE_CLAIM_PUBLISHER")
	if dir == "" {
		return
	}
	args := os.Args[slices.Index(os.Args, "--")+1:]
	gh := github.GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
		if slices.Equal(args, []string{"api", "repos/acme/app/issues/7"}) {
			return []byte(`{"number":7,"state":"open"}`), nil
		}
		if slices.Equal(args, []string{"api", "--paginate", "repos/acme/app/issues/7/comments?per_page=100"}) {
			return os.ReadFile(filepath.Join(dir, "history.json"))
		}
		if len(args) == 4 && args[1] == "repos/acme/app/issues/7/comments" && args[2] == "-f" {
			f, err := os.OpenFile(filepath.Join(dir, "posts"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
			if err != nil {
				return nil, err
			}
			_, err = fmt.Fprintln(f, args[3])
			closeErr := f.Close()
			if err != nil || closeErr != nil {
				return nil, errors.Join(err, closeErr)
			}
			author, err := os.ReadFile(filepath.Join(dir, "author"))
			if err != nil {
				return nil, err
			}
			return json.Marshal(map[string]any{"user": map[string]string{"login": string(author)}})
		}
		return nil, fmt.Errorf("unexpected gh call: %v", args)
	}}
	os.Exit(RunWithDeps(context.Background(), args, os.Stdout, os.Stderr, Deps{Projects: gh, Stdin: os.Stdin}))
}

func TestClaimPublisherStopsOnWrongAuthor(t *testing.T) {
	for _, route := range []string{"configured", "stored", "standalone"} {
		for _, transition := range []string{"claimed", "claim_released"} {
			t.Run(route+"/"+transition, func(t *testing.T) {
				dir := t.TempDir()
				t.Setenv("EXAMPLE_CLAIM_PUBLISHER", dir)
				write := func(name, value string) {
					t.Helper()
					if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0600); err != nil {
						t.Fatal(err)
					}
				}
				write("author", "wrong")
				history := `[]`
				if transition == "claim_released" {
					history = `[{"id":1,"body":"/metronome claim a","user":{"login":"pat"}}]`
				}
				write("history.json", history)
				self := []string{os.Args[0], "-test.run=^TestClaimPublisherChild$", "--"}
				command := append(slices.Clone(self), "github", "publish", "--claim=comment", "--instance=a", "--assignee=pat")
				var out, notes bytes.Buffer
				var state json.RawMessage
				var cursor int64
				fetches, advances := 0, 0
				transport := publishHealthTransport(func(req *http.Request) (*http.Response, error) {
					var value any = struct{}{}
					if strings.HasSuffix(req.URL.Path, "/batch") {
						fetches++
						batch := api.PublishBatch{Workstream: "default", Publisher: "incoming", State: state, Cursor: cursor}
						if cursor == 0 {
							batch.Transitions = []flow.Transition{{Seq: 1, ItemID: "I1", Ref: "acme/app#7", Transition: "ready"}, {Seq: 2, ItemID: "I1", Ref: "acme/app#7", Transition: transition}}
						}
						value = batch
					} else {
						var advance api.PublisherAdvanceRequest
						if err := json.NewDecoder(req.Body).Decode(&advance); err != nil {
							return nil, err
						}
						if advance.After != cursor {
							t.Errorf("advance at wrong cursor: %+v", advance)
						}
						advances++
						cursor = advance.Seq
						if advance.State != nil {
							state = bytes.Clone(advance.State)
						}
					}
					data, err := json.Marshal(value)
					return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(data))}, err
				})
				a := app{self: self, client: &api.Client{BaseURL: "http://example.com", HTTP: &http.Client{Transport: transport}}, out: &out, errOut: &notes}
				options := publishOptions{}
				path := "/v1/workstreams/default/publishers/incoming"
				if route == "stored" {
					options.provider, options.repo = "github", "acme/app"
					path = "/v1/workstreams/default/sources/incoming/publisher"
				}
				if route == "standalone" {
					args := []string{"--workstream=default", "--name=incoming", "--every=1ns", "--"}
					var stopped *publisherStoppedError
					if err := a.publish(t.Context(), append(args, command...)); !errors.As(err, &stopped) {
						t.Fatal(err)
					}
				} else {
					health := supervise.NewHealth(nil, nil)
					waits := 0
					supervise.Run(t.Context(), []supervise.Loop{{Name: "publisher", Every: time.Hour, Round: func(ctx context.Context) error {
						// Match buildLoop's redaction wrapper: the reporter must stop before the type is lost.
						err := a.publishRoute(ctx, path, "", "", 100, command, options)
						if err != nil {
							return fmt.Errorf("%s", err)
						}
						return nil
					}}}, supervise.Options{Health: health, Wait: func(context.Context, time.Duration) error {
						waits++
						if waits == 3 {
							return errors.New("retry limit for test")
						}
						return nil
					}})
					status := health.Snapshot().Loops[0]
					if status.State != "stopped" || waits != 0 || !strings.Contains(status.LastError, "correct credentials/claim identity") || status.NextRunAt != (time.Time{}) {
						t.Fatal(status, waits)
					}
				}
				posts, err := os.ReadFile(filepath.Join(dir, "posts"))
				var saved struct {
					Seq int64 `json:"seq"`
				}
				if json.Unmarshal(state, &saved) != nil || saved.Seq != 1 || cursor != 0 || advances != 1 || fetches != 1 || err != nil || strings.Count(string(posts), "body=") != 1 {
					t.Fatal(string(state), cursor, advances, fetches, string(posts), err, notes.String())
				}
				// Explicit restart after fixing credentials succeeds and retains prior completion.
				write("author", "pat")
				if err := a.publishRoute(t.Context(), path, "", "", 100, command, options); err != nil || cursor != 2 {
					t.Fatal(err, cursor, notes.String())
				}
				posts, err = os.ReadFile(filepath.Join(dir, "posts"))
				if err != nil || strings.Count(string(posts), "body=") != 2 {
					t.Fatal(string(posts), err)
				}
			})
		}
	}
}

func TestPublisherOtherFailuresStillRetry(t *testing.T) {
	for _, test := range []struct {
		provider string
		code     int
	}{{"github", 1}, {"", claimAuthorExitCode}} {
		t.Run(fmt.Sprint(test), func(t *testing.T) {
			var output bytes.Buffer
			fetches := 0
			transport := publishHealthTransport(func(req *http.Request) (*http.Response, error) {
				fetches++
				data, err := json.Marshal(api.PublishBatch{Transitions: []flow.Transition{{Seq: 1}}})
				return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(data))}, err
			})
			a := app{client: &api.Client{BaseURL: "http://example.com", HTTP: &http.Client{Transport: transport}}, out: &output, errOut: &output}
			health := supervise.NewHealth(nil, nil)
			waits := 0
			supervise.Run(t.Context(), []supervise.Loop{{Name: "publisher", Every: time.Hour, Round: func(ctx context.Context) error {
				return a.publishRoute(ctx, "/publisher", "", "", 100, []string{"sh", "-c", fmt.Sprintf("exit %d", test.code)}, publishOptions{provider: test.provider})
			}}}, supervise.Options{Health: health, Wait: func(context.Context, time.Duration) error {
				waits++
				if waits == 3 {
					return errors.New("done")
				}
				return nil
			}})
			if fetches != 3 || health.Snapshot().Loops[0].State == "stopped" {
				t.Fatal(fetches, health.Snapshot())
			}
		})
	}
}

func TestClaimPublisherStopsDespiteStateFailure(t *testing.T) {
	for _, invalid := range []bool{false, true} {
		t.Run(fmt.Sprint("invalid=", invalid), func(t *testing.T) {
			var output bytes.Buffer
			advances := 0
			transport := publishHealthTransport(func(req *http.Request) (*http.Response, error) {
				advances++
				return &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader(`{"message":"unavailable"}`))}, nil
			})
			a := app{client: &api.Client{BaseURL: "http://example.com", HTTP: &http.Client{Transport: transport}}, out: &output, errOut: &output}
			state := `{"seq":1}`
			if invalid {
				state = `{`
			}
			script := `printf '%s' "$1" > "$METRONOME_PUBLISHER_STATE"; exit 78`
			var stopped *publisherStoppedError
			_, committed, err := a.publishBatch(t.Context(), "/publisher", api.PublishBatch{Transitions: []flow.Transition{{Seq: 2}}}, "", "", []string{"sh", "-c", script, "sh", state}, publishOptions{provider: "github"})
			if !errors.As(err, &stopped) || committed || invalid && advances != 0 || !invalid && advances != 1 {
				t.Fatal(err, committed, advances)
			}
		})
	}
}
