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
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/ado"
	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/supervise"
)

func adoHTTPError(status int) error {
	return &exec.ExitError{Stderr: []byte(fmt.Sprintf("ERROR: secret-sentinel HTTP %d", status))}
}

func TestADOMirrorHealthProcess(t *testing.T) {
	mode := os.Getenv("METRONOME_TEST_ADO_HEALTH")
	if mode == "" {
		return
	}
	az := ado.AZ{Run: func(_ context.Context, args ...string) ([]byte, error) {
		if mode == "preflight" {
			t.Fatal("preflight failure invoked az")
		}
		resource := args[slices.Index(args, "--resource")+1]
		switch resource {
		case "wiql":
			if mode == "marker_recovery" {
				return []byte(`{"queryResultType":"workItem","workItems":[{"id":101}]}`), nil
			}
			return []byte(`{"queryResultType":"workItem","workItems":[]}`), nil
		case "workitemsbatch":
			if mode == "marker_recovery" {
				data, err := os.ReadFile(args[slices.Index(args, "--in-file")+1])
				if err != nil {
					t.Fatal(err)
				}
				var request struct{ IDs []int }
				if err := json.Unmarshal(data, &request); err != nil {
					t.Fatal(err)
				}
				if slices.Contains(request.IDs, 101) {
					return []byte(`{"count":1,"value":[{"id":101,"rev":1,"fields":{"System.TeamProject":"acme","System.WorkItemType":"Task","System.State":"New","System.Title":"Child","System.Tags":"metronome:slice:laptop-a:I3.1:g1"},"relations":[{"rel":"System.LinkTypes.Hierarchy-Reverse","url":"https://example.com/_apis/wit/workItems/12"}]}]}`), nil
				}
			}
			return []byte(`{"count":1,"value":[{"id":12,"rev":1,"fields":{"System.TeamProject":"acme","System.WorkItemType":"Feature","System.State":"New"}}]}`), nil
		case "workitemtypefields":
			if mode == "create_config" {
				return nil, adoHTTPError(404)
			}
			if mode == "preflight_failed" || mode == "retry_exhausted" {
				return nil, errors.New("metadata unavailable")
			}
			return []byte(`{"value":[]}`), nil
		case "workitemtypes":
			if mode == "completion_long" {
				return []byte(`{"states":[{"name":"New"},{"name":"Closed"}]}`), nil
			}
			return []byte(`{"states":[{"name":"New"}]}`), nil
		case "workitems":
			if mode == "completion_long" && slices.Contains(args, "GET") {
				id := 123456789
				for _, arg := range args {
					if strings.HasPrefix(arg, "id=") {
						fmt.Sscanf(arg, "id=%d", &id)
					}
				}
				kind := "Task"
				if id == 123456790 {
					kind = "Other"
				}
				return []byte(fmt.Sprintf(`{"id":%d,"rev":1,"fields":{"System.TeamProject":"acme","System.WorkItemType":%q,"System.State":"New","System.Title":"Child"},"relations":[{"rel":"System.LinkTypes.Hierarchy-Reverse","url":"https://example.com/_apis/wit/workItems/12"}]}`, id, kind)), nil
			}
			if slices.Contains(args, "PATCH") {
				return nil, adoHTTPError(400)
			}
			if mode == "create_auth_required" {
				return nil, adoHTTPError(401)
			}
			if mode == "opaque_create" {
				return nil, &exec.ExitError{Stderr: []byte("TF401320: Rule Error")}
			}
			if mode == "create_failed" {
				return nil, adoHTTPError(400)
			}
			if mode == "create_rate_limited" {
				return nil, adoHTTPError(429)
			}
			if mode == "create_forbidden" {
				return nil, adoHTTPError(403)
			}
			return []byte(`{"id":101,"rev":1,"fields":{"System.TeamProject":"acme","System.WorkItemType":"Task","System.State":"New","System.Title":"Child","System.Tags":"metronome:slice:laptop-a:I3.1:g1"},"relations":[{"rel":"System.LinkTypes.Hierarchy-Reverse","url":"https://example.com/_apis/wit/workItems/12"}]}`), nil
		}
		return nil, errors.New("unexpected fixture request")
	}}
	options := ado.PublishOptions{Org: "https://dev.azure.com/example", Project: "acme", Instance: "laptop-a", Assignee: "pat@example.com", StateFile: os.Getenv("METRONOME_PUBLISHER_STATE"), SliceType: "Task", SliceSinceSet: true, Mapping: map[string]string{}}
	if mode == "completion_long" {
		options.TypeMapping = map[string]map[string]string{"Task": {"done": "Closed"}}
	}
	if mode == "opaque_create" {
		// This exercises the summary of an exhausted fence, not the create age floor.
		policy := ado.DefaultRetryPolicy
		policy.CreateMinAge = 0
		options.Retry = &policy
	}
	if mode == "invalid_state" {
		options.TypeMapping = map[string]map[string]string{"Task": {"slice_created": "Invalid"}}
	}
	if err := az.Publish(t.Context(), options, os.Stdin, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}
func TestADOMirrorIssuesPersistInLoopSummary(t *testing.T) {
	for _, code := range []string{"create_failed", "create_forbidden", "create_rate_limited", "invalid_state", "create_config", "preflight_failed", "retry_exhausted", "create_auth_required", "opaque_create", "create_forbidden_marker_recovery", "create_rate_limited_marker_recovery"} {
		t.Run(code, func(t *testing.T) {
			var state json.RawMessage
			var cursor int64
			var out, notes bytes.Buffer
			round := 0
			transport := publishHealthTransport(func(req *http.Request) (*http.Response, error) {
				var value any = struct{}{}
				if strings.HasSuffix(req.URL.Path, "/batch") {
					batch := api.PublishBatch{Workstream: "default", Publisher: "ado", Cursor: cursor, State: state}
					if round == 0 {
						batch.Transitions = []flow.Transition{{Seq: 1, ItemID: "I3", Ref: "AB#12", SliceID: "I3.1", PlanGen: 1, SliceCreatedSeq: 1, SliceTitle: "Child", Transition: flow.TransitionSliceCreated}}
					}
					if round == 1 {
						batch.Transitions = []flow.Transition{{Seq: 2, ItemID: "I3", Ref: "AB#12", Transition: "executing"}}
					}
					value = batch
				} else {
					var advance api.PublisherAdvanceRequest
					if err := json.NewDecoder(req.Body).Decode(&advance); err != nil {
						return nil, err
					}
					if advance.After != cursor {
						t.Fatal(advance, cursor)
					}
					cursor = advance.Seq
					if advance.State != nil {
						state = bytes.Clone(advance.State)
					}
				}
				body, err := json.Marshal(value)
				return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body))}, err
			})
			a := app{client: &api.Client{BaseURL: "http://example.com", HTTP: &http.Client{Transport: transport}}, out: &out, errOut: &notes}
			health := supervise.NewHealth(nil, nil)
			supervise.Run(t.Context(), []supervise.Loop{{Name: "publish", Every: time.Hour, Round: func(ctx context.Context) error {
				mode := strings.TrimSuffix(code, "_marker_recovery")
				if round > 0 && strings.HasSuffix(code, "_marker_recovery") {
					mode = "marker_recovery"
				}
				return a.publishRoute(ctx, "/publisher", "", "", 1, []string{os.Args[0], "-test.run=^TestADOMirrorHealthProcess$"}, publishOptions{sliceLifecycle: true, env: []string{"METRONOME_TEST_ADO_HEALTH=" + mode}})
			}}}, supervise.Options{Health: health, Wait: func(context.Context, time.Duration) error {
				status := health.Snapshot().Loops[0]
				expected := strings.TrimSuffix(code, "_marker_recovery")
				if code == "opaque_create" {
					expected = "retry_exhausted"
					if round < 5 {
						expected = "create_ambiguous"
					}
				}
				if code == "retry_exhausted" {
					expected = "preflight_failed"
				}
				if strings.Contains(notes.String(), "secret-sentinel") {
					t.Fatal("raw transport error leaked", notes.String())
				}
				if strings.Contains(status.Summary, expected+": slice I3.1: "+expected) {
					t.Fatal("duplicated issue code", status.Summary)
				}
				if status.State != "healthy" || !strings.Contains(status.Summary, expected) || !strings.Contains(status.Summary, "I3.1") {
					t.Fatal(status, notes.String(), string(state))
				}
				round++
				limit := 3
				if code == "retry_exhausted" || code == "opaque_create" {
					limit = 8
				}
				if round == limit {
					return errors.New("done")
				}
				return nil
			}})
			if cursor != 2 {
				t.Fatal("cursor", cursor)
			}
		})
	}
}

func TestADOMirrorPreflightHoldsExternalCursor(t *testing.T) {
	state := json.RawMessage(`{"items":{}}`)
	batch := api.PublishBatch{Workstream: "default", Publisher: "ado", Cursor: 10, State: state,
		Transitions: []flow.Transition{
			{Seq: 11, ItemID: "I3", Ref: "AB#12", SliceID: "I3.1", PlanGen: 1, SliceCreatedSeq: 11, Transition: flow.TransitionSliceCreated},
			{Seq: 12, ItemID: "I3", Ref: "AB#12", SliceID: "I3.2", SliceCreatedSeq: 12, Transition: flow.TransitionSliceCreated},
		},
	}
	var out, notes bytes.Buffer
	advances := 0
	transport := publishHealthTransport(func(req *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(req.URL.Path, "/batch") {
			advances++
			t.Error("preflight failure attempted to advance publisher", req.URL.Path)
		}
		body, err := json.Marshal(batch)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body))}, err
	})
	a := app{client: &api.Client{BaseURL: "http://example.com", HTTP: &http.Client{Transport: transport}}, out: &out, errOut: &notes}
	err := a.publishRoute(t.Context(), "/publisher", "", "", 100,
		[]string{os.Args[0], "-test.run=^TestADOMirrorHealthProcess$"},
		publishOptions{sliceLifecycle: true, env: []string{"METRONOME_TEST_ADO_HEALTH=preflight"}})
	if err == nil || !strings.Contains(err.Error(), "cursor stays at 10") || advances != 0 || !strings.Contains(notes.String(), "--slice-lifecycle") {
		t.Fatal(err, advances, notes.String())
	}
}

func TestADOCompletionWarningsPreviewAndIdlePersistence(t *testing.T) {
	var state json.RawMessage
	seed := map[string]any{"items": map[string]any{}, "slice_type": "Task", "config": "Task"}
	bindings := map[string]any{}
	for i := 0; i < 3; i++ {
		id := fmt.Sprintf("I1234.%d", 12+i)
		bindings["AB#12/"+id+"/g1"] = map[string]any{"ref": "AB#12", "item": "I1234", "slice": id, "gen": 1, "created": 1, "id": 123456789 + i}
	}
	seed["slices"] = bindings
	state, _ = json.Marshal(seed)
	var cursor int64
	var out, notes bytes.Buffer
	round, advances := 0, 0
	transport := publishHealthTransport(func(req *http.Request) (*http.Response, error) {
		var value any = struct{}{}
		if strings.HasSuffix(req.URL.Path, "/batch") {
			batch := api.PublishBatch{Workstream: "default", Publisher: "ado", Cursor: cursor, State: state}
			if round == 0 {
				batch.Transitions = []flow.Transition{{Seq: 2, Ref: "AB#12", ItemID: "I1234", Transition: "done"}}
			}
			value = batch
		} else {
			advances++
			var advance api.PublisherAdvanceRequest
			if err := json.NewDecoder(req.Body).Decode(&advance); err != nil {
				return nil, err
			}
			cursor = advance.Seq
			if advance.State != nil {
				state = bytes.Clone(advance.State)
			}
		}
		data, err := json.Marshal(value)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(data))}, err
	})
	a := app{client: &api.Client{BaseURL: "http://example.com", HTTP: &http.Client{Transport: transport}}, out: &out, errOut: &notes}
	health := supervise.NewHealth(nil, nil)
	var saved json.RawMessage
	initialAdvances := 0
	supervise.Run(t.Context(), []supervise.Loop{{Name: "publish", Every: time.Hour, Round: func(ctx context.Context) error {
		mode := "completion_long"
		if round > 0 {
			mode = "preflight"
		}
		return a.publishRoute(ctx, "/publisher", "", "", 10, []string{os.Args[0], "-test.run=^TestADOMirrorHealthProcess$"}, publishOptions{sliceLifecycle: true, env: []string{"METRONOME_TEST_ADO_HEALTH=" + mode}})
	}}}, supervise.Options{Health: health, Wait: func(context.Context, time.Duration) error {
		status := health.Snapshot().Loops[0]
		h := readPublisherHealth(state)
		if status.State != "healthy" || len(h.Issues) != 3 || h.HasPending || len(h.TrackedRefs) != 0 {
			t.Fatal(status, string(state), notes.String())
		}
		for i := 0; i < 3; i++ {
			identity := fmt.Sprintf("slice I1234.%d: AB#%d", 12+i, 123456789+i)
			if !strings.Contains(status.Summary, identity) {
				t.Fatal(status)
			}
		}
		if !strings.Contains(status.Summary, "HTTP 400") || !strings.Contains(status.Summary, "marker_elsewhere") || strings.Contains(status.Summary, "completion_unresolved: slice") || strings.Contains(status.Summary+notes.String()+string(state), "sentinel") || len([]rune(status.Summary)) > 400 {
			t.Fatal(status, notes.String(), string(state))
		}
		if round == 0 {
			saved = bytes.Clone(state)
			initialAdvances = advances
		} else if !bytes.Equal(saved, state) || advances != initialAdvances {
			t.Fatal("idle warning changed", string(state), advances)
		}
		round++
		if round == 25 {
			return errors.New("done")
		}
		return nil
	}})
	if cursor != 2 || round != 25 {
		t.Fatal(cursor, round)
	}
}
