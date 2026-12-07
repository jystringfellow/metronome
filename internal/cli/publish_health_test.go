package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/supervise"
)

type publishHealthTransport func(*http.Request) (*http.Response, error)

func TestPublisherHealthHousekeeping(t *testing.T) {
	health := readPublisherHealth(json.RawMessage(`{"metronome_health":{"config":"old","tracked_refs":{"example":4}}}`))
	if health.needsHousekeeping(publishOptions{}, map[string]int64{"example": 4, "other": 9}) {
		t.Fatal("equal or untracked departure triggered cleanup")
	}
	if !health.needsHousekeeping(publishOptions{}, map[string]int64{"example": 5}) {
		t.Fatal("departure did not trigger cleanup")
	}
	if !health.needsHousekeeping(publishOptions{checkHealthConfig: true, healthConfig: "new"}, nil) {
		t.Fatal("changed config did not trigger cleanup")
	}
	if health.needsHousekeeping(publishOptions{checkHealthConfig: true, healthConfig: "old"}, nil) {
		t.Fatal("unchanged config triggered cleanup")
	}
	if !readPublisherHealth(json.RawMessage(`{"metronome_health":{"has_pending":true}}`)).needsHousekeeping(publishOptions{}, nil) {
		t.Fatal("pending did not trigger cleanup")
	}
}

func TestPublisherIdleHousekeeping(t *testing.T) {
	for _, test := range []struct {
		name, initial string
		options       publishOptions
		departed      map[string]int64
	}{
		{"pending", `{"metronome_health":{"has_pending":true}}`, publishOptions{}, nil},
		{"config", `{"metronome_health":{"config":"old"}}`, publishOptions{checkHealthConfig: true, healthConfig: "new"}, nil},
		{"departure", `{"metronome_health":{"tracked_refs":{"example":4}}}`, publishOptions{}, map[string]int64{"example": 5}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("METRONOME_PUBLISHER_CONFIG", "inherited")
			t.Setenv("METRONOME_PUBLISH_ROUND", "inherited")
			var out, notes bytes.Buffer
			state := json.RawMessage(test.initial)
			advances, fetches := 0, 0
			transport := publishHealthTransport(func(req *http.Request) (*http.Response, error) {
				var value any = struct{}{}
				if strings.HasSuffix(req.URL.Path, "/batch") {
					fetches++
					value = api.PublishBatch{Workstream: "default", Publisher: "example", Cursor: 10, State: state, AdoptedAway: test.departed, More: true}
				} else {
					var advance api.PublisherAdvanceRequest
					if err := json.NewDecoder(req.Body).Decode(&advance); err != nil {
						return nil, err
					}
					if advance.After != 10 || advance.Seq != 10 {
						t.Fatalf("housekeeping cursor: %+v", advance)
					}
					advances++
					state = bytes.Clone(advance.State)
				}
				body, err := json.Marshal(value)
				return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body))}, err
			})
			a := app{client: &api.Client{BaseURL: "http://example.com", HTTP: &http.Client{Transport: transport}}, out: &out, errOut: &notes, envSecrets: []string{"example-secret"}}
			script := `if IFS= read -r record; then exit 8; fi
test "$METRONOME_PUBLISH_ROUND" != inherited || exit 9
printf 'called:%s\n' "${METRONOME_PUBLISHER_CONFIG-unset}"
printf 'slice I1.2: example-secret\n' >&2
printf '{"metronome_health":{"issues":[{"code":"pending","summary":"example-secret"}],"issues_overflow":2}}' > "$METRONOME_PUBLISHER_STATE"`
			health := supervise.NewHealth(nil, nil)
			var summaries []string
			supervise.Run(t.Context(), []supervise.Loop{{Name: "publish", Every: time.Hour, Round: func(ctx context.Context) error {
				return a.publishRoute(ctx, "/publisher", "", "", 1, []string{"sh", "-c", script}, test.options)
			}}}, supervise.Options{Health: health, Wait: func(context.Context, time.Duration) error {
				status := health.Snapshot().Loops[0]
				if status.State != "healthy" {
					t.Fatal(status)
				}
				summaries = append(summaries, status.Summary)
				if len(summaries) == 2 {
					state = json.RawMessage(`{}`)
				}
				if len(summaries) == 3 {
					return errors.New("done")
				}
				return nil
			}})
			wantConfig := "unset"
			if test.options.checkHealthConfig {
				wantConfig = "new"
			}
			if advances != 1 || fetches != 3 || out.String() != "called:"+wantConfig+"\n" {
				t.Fatalf("advances=%d fetches=%d output=%q", advances, fetches, out.String())
			}
			for _, summary := range summaries[:2] {
				if !strings.Contains(summary, "pending: [redacted] (+2 more)") || strings.Contains(summary, "example-secret") {
					t.Fatal(summary)
				}
			}
			if !strings.Contains(summaries[0], "slice I1.2: [redacted]") || summaries[2] != "nothing to publish" || strings.Contains(notes.String(), "example-secret") {
				t.Fatal(summaries, notes.String())
			}
		})
	}
}

func (transport publishHealthTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return transport(req)
}

func TestPublishWarningHealth(t *testing.T) {
	const secret = "example-secret"
	type page struct {
		kind string
		seq  int64
		more bool
	}
	for _, tc := range []struct {
		name            string
		first           []page
		cursor          int64
		failure         string
		persisted       bool
		recoverNonEmpty bool
	}{
		{"two clean pages", []page{{"warning", 1, true}, {"clean", 2, false}}, 2, "", true, false},
		{"page two fetch fails", []page{{"warning", 1, true}, {"fetch error", 0, false}}, 1, "page two unavailable", true, false},
		{"page two publisher fails", []page{{"warning", 1, true}, {"failure", 2, false}}, 1, "command exited 5; cursor stays at 1", true, true},
		{"partial page commit", []page{{"partial", 1, false}}, 0, "command exited 5; cursor stays at 0", true, false},
		{"unacknowledged warning", []page{{"uncommitted", 1, false}}, 0, "command exited 5; cursor stays at 0", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, notes bytes.Buffer
			var cursor int64
			var saved json.RawMessage
			const wantIdle = "nothing to publish"
			const wantPublished = "published 1 transition"
			wantRecovery, cursorAfterRecovery := wantIdle, tc.cursor
			recovery := page{"idle", 0, false}
			if tc.recoverNonEmpty {
				cursorAfterRecovery++
				recovery = page{"clean", cursorAfterRecovery, false}
				wantRecovery = wantPublished
			}
			rounds := [][]page{tc.first, {recovery}, {{"idle", 0, false}}, {{"clean", cursorAfterRecovery + 1, false}}, {{"idle", 0, false}}}
			round, index := 0, 0
			var advances []api.PublisherAdvanceRequest
			transport := publishHealthTransport(func(req *http.Request) (*http.Response, error) {
				status := http.StatusOK
				var value any = struct{}{}
				switch {
				case strings.HasSuffix(req.URL.Path, "/batch"):
					if index >= len(rounds[round]) {
						t.Errorf("unexpected batch request in round %d", round)
						return nil, errors.New("unexpected batch")
					}
					current := rounds[round][index]
					index++
					batch := api.PublishBatch{Cursor: cursor, State: saved, More: current.more}
					if current.seq != 0 {
						batch.Transitions = []flow.Transition{{Seq: current.seq, Ref: current.kind}}
					}
					value = batch
					if current.kind == "fetch error" {
						status, value = http.StatusServiceUnavailable, map[string]string{"message": "page two unavailable"}
					}
				case strings.HasSuffix(req.URL.Path, "/advance"):
					var advance api.PublisherAdvanceRequest
					if err := json.NewDecoder(req.Body).Decode(&advance); err != nil || advance.After != cursor {
						t.Errorf("advance %+v at %d: %v", advance, cursor, err)
					}
					if advance.State != nil {
						saved = advance.State
					}
					cursor = advance.Seq
					advances = append(advances, advance)
				default:
					t.Errorf("unexpected path %s", req.URL.Path)
					return nil, errors.New("unexpected path")
				}
				body, err := json.Marshal(value)
				return &http.Response{StatusCode: status, Body: io.NopCloser(bytes.NewReader(body))}, err
			})
			a := app{client: &api.Client{BaseURL: "http://example.com", HTTP: &http.Client{Transport: transport}}, out: &out, errOut: &notes, envSecrets: []string{secret}}
			const script = `
IFS= read -r record
case "$record" in
  *'"ref":"warning"'*|*'"ref":"partial"'*|*'"ref":"uncommitted"'*)
    printf 'AB#12: invalid ' >&2
    printf 'State %s %s\nAB#13: invalid State other' "$1" "$2" >&2 ;;
esac
case "$record" in
  *'"ref":"partial"'*) printf '{"saved":true}' > "$METRONOME_PUBLISHER_STATE"; exit 5 ;;
  *'"ref":"failure"'*|*'"ref":"uncommitted"'*) exit 5 ;;
esac
`
			health := supervise.NewHealth(nil, nil)
			notice := &publishNotice{}
			var statuses []supervise.LoopStatus
			supervise.Run(t.Context(), []supervise.Loop{{Name: "publish", Every: time.Hour, Round: func(ctx context.Context) error {
				return a.publishRoute(ctx, "/publisher", "", "", 1, []string{"sh", "-c", script, "sh", secret, strings.Repeat("é", 330)}, publishOptions{notice: notice})
			}}}, supervise.Options{Health: health, Wait: func(context.Context, time.Duration) error {
				statuses = append(statuses, health.Snapshot().Loops[0])
				if round == 0 && cursor != tc.cursor {
					t.Errorf("cursor: got %d want %d", cursor, tc.cursor)
				}
				if round == 1 && cursor != cursorAfterRecovery {
					t.Errorf("recovery cursor: got %d want %d", cursor, cursorAfterRecovery)
				}
				if index != len(rounds[round]) {
					t.Errorf("round %d fetched %d pages, want %d", round, index, len(rounds[round]))
				}
				round, index = round+1, 0
				if round == len(rounds) {
					return errors.New("test rounds complete")
				}
				return nil
			}})
			if len(statuses) != len(rounds) || strings.Contains(notes.String(), secret) {
				t.Fatal(statuses, notes.String())
			}
			if tc.failure != "" {
				if status := statuses[0]; status.State != "failing" || !strings.Contains(status.LastError, tc.failure) || strings.Contains(status.LastError, "AB#12") {
					t.Fatal(status)
				}
			} else if status := statuses[0]; status.State != "healthy" || !strings.Contains(status.Summary, "published 2 transitions") || !strings.HasPrefix(status.Summary, "AB#12:") {
				t.Fatal(status)
			}
			for _, status := range statuses[1:] {
				if status.State != "healthy" || status.LastError != statuses[0].LastError || strings.Contains(status.Summary, secret) || utf8.RuneCountInString(status.Summary) > 300 {
					t.Fatal(status)
				}
			}
			for index, want := range []string{wantRecovery, wantIdle} {
				summary := statuses[index+1].Summary
				if tc.persisted {
					if !strings.HasPrefix(summary, "AB#12:") || !strings.HasSuffix(summary, "(+1 more); "+want) || !strings.Contains(summary, "[redacted]") {
						t.Fatal(summary)
					}
				} else if summary != want {
					t.Fatal(summary)
				}
			}
			if statuses[3].Summary != wantPublished || statuses[4].Summary != wantIdle {
				t.Fatal(statuses)
			}
			if tc.name == "partial page commit" && (len(advances) != 2 || advances[0].After != advances[0].Seq || string(advances[0].State) != `{"saved":true}`) {
				t.Fatalf("advances: %+v", advances)
			}
		})
	}
}

func TestRedactingOutputNotifiesCompleteRedactedLines(t *testing.T) {
	var out bytes.Buffer
	var lines []string
	writer := redactingOutput{writer: &out, redact: func(value string) string {
		return strings.ReplaceAll(value, "example-secret", "[redacted]")
	}, onLine: func(line string) { lines = append(lines, line) }}
	for _, fragment := range []string{"AB#12: invalid State example-", "secret\nAB#13: invalid State ", "example-secret"} {
		if _, err := io.WriteString(&writer, fragment); err != nil {
			t.Fatal(err)
		}
	}
	if len(lines) != 1 {
		t.Fatal(lines)
	}
	if err := writer.flush(); err != nil || len(lines) != 2 || strings.Join(lines, "") != out.String() ||
		lines[0] != "AB#12: invalid State [redacted]\n" || lines[1] != "AB#13: invalid State [redacted]" {
		t.Fatal(lines, out.String(), err)
	}
}

func TestPublisherIdleDoesNotInvokeWithoutWork(t *testing.T) {
	for _, test := range []struct {
		name, state string
		options     publishOptions
		departed    map[string]int64
	}{
		{"ordinary", `{}`, publishOptions{}, nil},
		{"absent", `null`, publishOptions{}, nil},
		{"malformed health", `{"metronome_health":{"has_pending":"yes"}}`, publishOptions{}, nil},
		{"unchecked config", `{"metronome_health":{"config":"old"}}`, publishOptions{healthConfig: "new"}, nil},
		{"empty config", `{"metronome_health":{"config":""}}`, publishOptions{checkHealthConfig: true, healthConfig: "new"}, nil},
		{"same config", `{"metronome_health":{"config":"same"}}`, publishOptions{checkHealthConfig: true, healthConfig: "same"}, nil},
		{"equal departure", `{"metronome_health":{"tracked_refs":{"example":4}}}`, publishOptions{}, map[string]int64{"example": 4}},
		{"older departure", `{"metronome_health":{"tracked_refs":{"example":4}}}`, publishOptions{}, map[string]int64{"example": 3}},
		{"untracked departure", `{"metronome_health":{"tracked_refs":{"example":4}}}`, publishOptions{}, map[string]int64{"other": 5}},
	} {
		t.Run(test.name, func(t *testing.T) {
			fetches := 0
			transport := publishHealthTransport(func(req *http.Request) (*http.Response, error) {
				if !strings.HasSuffix(req.URL.Path, "/batch") {
					t.Fatalf("unexpected advance: %s", req.URL)
				}
				fetches++
				body, err := json.Marshal(api.PublishBatch{Cursor: 10, State: json.RawMessage(test.state), AdoptedAway: test.departed, More: true})
				return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body))}, err
			})
			var out bytes.Buffer
			a := app{client: &api.Client{BaseURL: "http://example.com", HTTP: &http.Client{Transport: transport}}, out: &out, errOut: &out}
			// A deliberately missing command makes any invocation observable as an error.
			if err := a.publishRoute(t.Context(), "/publisher", "", "", 1, []string{"/no-such-publisher"}, test.options); err != nil || fetches != 1 {
				t.Fatal(err, fetches)
			}
		})
	}
}

func TestPublisherRoundEnvironmentAndDurableIssues(t *testing.T) {
	for _, config := range []string{"desired", ""} {
		t.Run("config="+config, func(t *testing.T) {
			t.Setenv("METRONOME_PUBLISH_ROUND", "inherited")
			t.Setenv("METRONOME_PUBLISHER_CONFIG", "inherited")
			var out, notes bytes.Buffer
			var state json.RawMessage
			var cursor int64
			round, page, calls := 0, 0, 0
			transport := publishHealthTransport(func(req *http.Request) (*http.Response, error) {
				var value any = struct{}{}
				if strings.HasSuffix(req.URL.Path, "/batch") {
					if req.URL.Query().Get("slice_lifecycle") != "1" {
						t.Fatal(req.URL)
					}
					batch := api.PublishBatch{Cursor: cursor, State: state}
					if round != 2 {
						page++
						batch.Transitions = []flow.Transition{{Seq: cursor + 1}}
						batch.More = round == 0 && page == 1
					}
					value = batch
				} else {
					var advance api.PublisherAdvanceRequest
					if err := json.NewDecoder(req.Body).Decode(&advance); err != nil {
						return nil, err
					}
					if advance.After != cursor || advance.Seq != cursor+1 {
						t.Fatal(advance)
					}
					cursor = advance.Seq
					if advance.State != nil {
						state = bytes.Clone(advance.State)
					}
					calls++
				}
				body, err := json.Marshal(value)
				return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body))}, err
			})
			a := app{client: &api.Client{BaseURL: "http://example.com", HTTP: &http.Client{Transport: transport}}, out: &out, errOut: &notes}
			// Only the first page creates health. Later pages and rounds leave it alone.
			script := `cat >/dev/null
printf '%s:%s\n' "$METRONOME_PUBLISH_ROUND" "${METRONOME_PUBLISHER_CONFIG-unset}"
if test "$(cat "$METRONOME_PUBLISHER_STATE")" = null; then
printf '{"metronome_health":{"issues_overflow":2}}' > "$METRONOME_PUBLISHER_STATE"
fi`
			health := supervise.NewHealth(nil, nil)
			var summaries []string
			supervise.Run(t.Context(), []supervise.Loop{{Name: "publish", Every: time.Hour, Round: func(ctx context.Context) error {
				return a.publishRoute(ctx, "/publisher", "", "", 1, []string{"sh", "-c", script}, publishOptions{sliceLifecycle: true, checkHealthConfig: true, healthConfig: config, env: []string{"METRONOME_PUBLISH_ROUND=override", "METRONOME_PUBLISHER_CONFIG=override"}})
			}}}, supervise.Options{Health: health, Wait: func(context.Context, time.Duration) error {
				status := health.Snapshot().Loops[0]
				if status.State != "healthy" {
					t.Fatal(status)
				}
				summaries = append(summaries, status.Summary)
				round++
				page = 0
				if round == 3 {
					state = json.RawMessage(`{}`)
				}
				if round == 4 {
					return errors.New("done")
				}
				return nil
			}})
			lines := strings.Split(strings.TrimSpace(out.String()), "\n")
			var rounds []string
			for _, line := range lines {
				if strings.HasPrefix(line, "published ") {
					continue
				}
				id, value, ok := strings.Cut(line, ":")
				if !ok || id == "" || id == "inherited" || id == "override" || value != config {
					t.Fatal(line)
				}
				rounds = append(rounds, id)
			}
			if calls != 4 || len(rounds) != 4 || rounds[0] != rounds[1] || rounds[1] == rounds[2] || rounds[2] == rounds[3] {
				t.Fatal(calls, rounds)
			}
			for _, summary := range summaries[:3] {
				if !strings.HasPrefix(summary, "publisher issues (+2 more);") {
					t.Fatal(summaries)
				}
			}
			if summaries[3] != "published 1 transition" {
				t.Fatal(summaries)
			}
		})
	}
}

func TestPublisherSliceWarningsRedactConfiguredBearer(t *testing.T) {
	var out, notes bytes.Buffer
	transport := publishHealthTransport(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
	})
	a := app{client: &api.Client{BaseURL: "http://example.com", HTTP: &http.Client{Transport: transport}}, out: &out, errOut: &notes}
	script := `cat >/dev/null
printf 'slice I1.1: bearer-' >&2
printf 'sentinel\nAB#12: slice I1.2: bearer-sentinel\nAB#12: invalid State bearer-sentinel' >&2`
	lines, committed, err := a.publishBatch(t.Context(), "/publisher", api.PublishBatch{Transitions: []flow.Transition{{Seq: 1}}}, "", "", []string{"sh", "-c", script}, publishOptions{bearer: "bearer-sentinel"})
	if err != nil || !committed || len(lines) != 3 || strings.Contains(notes.String(), "bearer-sentinel") {
		t.Fatal(lines, committed, err, notes.String())
	}
	for _, line := range lines {
		if !strings.Contains(line, "[redacted]") {
			t.Fatal(line)
		}
	}
}

func TestPublisherRetainedIssueSummariesAfterCleanRoundAndRestart(t *testing.T) {
	for _, issues := range []string{
		`[{"code":"invalid_state","summary":"slice I1.2: invalid_state"},{"code":"retry_exhausted","summary":"slice I1.1: retry_exhausted (create_ambiguous)"}]`,
		`[{"code":"create_failed","summary":"slice I1.1: create_failed"},{"code":"invalid_state","summary":"slice I1.2: invalid_state"},{"code":"create_forbidden","summary":"slice I2.1: create_forbidden"}]`,
		`[{"code":"create_failed","summary":"slice I1.1: create_failed"},{"code":"invalid_state","summary":"slice I1.2: invalid_state"},{"code":"create_forbidden","summary":"slice I2.1: create_forbidden"},{"code":"child_missing","summary":"slice I2.2: child_missing"}]`,
	} {
		t.Run(issues, func(t *testing.T) {
			state := json.RawMessage(`{"metronome_health":{"issues":` + issues + `,"issues_overflow":2}}`)
			expected := readPublisherHealth(state)
			var cursor int64
			var out, notes bytes.Buffer
			transport := publishHealthTransport(func(req *http.Request) (*http.Response, error) {
				var value any = struct{}{}
				if strings.HasSuffix(req.URL.Path, "/batch") {
					batch := api.PublishBatch{Cursor: cursor, State: state}
					if cursor == 0 {
						batch.Transitions = []flow.Transition{{Seq: 1, ItemID: "I3", Ref: "AB#13", Transition: "executing"}}
					}
					value = batch
				} else {
					var advance api.PublisherAdvanceRequest
					if err := json.NewDecoder(req.Body).Decode(&advance); err != nil {
						return nil, err
					}
					cursor = advance.Seq
				}
				body, err := json.Marshal(value)
				return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body))}, err
			})
			a := app{client: &api.Client{BaseURL: "http://example.com", HTTP: &http.Client{Transport: transport}}, out: &out, errOut: &notes}
			for _, rounds := range []int{2, 1} { // A clean publish, an idle round, then a fresh supervisor.
				health := supervise.NewHealth(nil, nil)
				round := 0
				supervise.Run(t.Context(), []supervise.Loop{{Name: "publish", Every: time.Hour, Round: func(ctx context.Context) error {
					return a.publishRoute(ctx, "/publisher", "", "", 10, []string{"sh", "-c", "cat >/dev/null"}, publishOptions{})
				}}}, supervise.Options{Health: health, Wait: func(context.Context, time.Duration) error {
					status := health.Snapshot().Loops[0]
					for _, issue := range expected.Issues[:min(len(expected.Issues), 3)] {
						if status.State != "healthy" || !strings.Contains(status.Summary, issue.Summary) {
							t.Errorf("retained issue missing after clean work/restart: %q, want %q", status.Summary, issue.Summary)
						}
					}
					if !strings.Contains(status.Summary, fmt.Sprintf("(+%d more)", max(0, len(expected.Issues)-3)+2)) || utf8.RuneCountInString(status.Summary) > 300 {
						t.Error(status.Summary)
					}
					round++
					if round == rounds {
						return errors.New("done")
					}
					return nil
				}})
			}
		})
	}
}
