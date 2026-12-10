package cli_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
)

func notionTransition(id, kind string) flow.Transition {
	return flow.Transition{Ref: "notion:" + id, Transition: kind, Seq: 8, Workstream: "example"}
}

func notionParent(t *testing.T, notionURL string, batch api.PublishBatch) (func(...string) (string, int), func() api.PublishBatch) {
	t.Helper()
	var lock sync.Mutex
	const endpoint = "/v1/workstreams/example/publishers/notion"
	tracker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lock.Lock()
		defer lock.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET " + endpoint + "/batch":
			_ = json.NewEncoder(w).Encode(batch)
		case "POST " + endpoint + "/advance":
			var request api.PublisherAdvanceRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.After != batch.Cursor || request.Seq < batch.Cursor || len(request.State) > flow.MaxPublisherState {
				t.Errorf("invalid advance: %v", err)
				w.WriteHeader(400)
				return
			}
			if request.State != nil {
				batch.State = request.State
			}
			if request.Seq != batch.Cursor {
				batch.Cursor = request.Seq
				batch.Transitions = nil
			}
			fmt.Fprint(w, `{}`)
		default:
			t.Errorf("unexpected tracker request: %s %s", r.Method, r.URL)
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(tracker.Close)
	t.Setenv("METRONOME_TEST_NOTION_URL", notionURL)
	t.Setenv("NOTION_TOKEN", notionToken)
	child := helper(t, "notion-metronome", "notion", "publish", "--database", notionSource, "--token-env", "NOTION_TOKEN")
	return func(extra ...string) (string, int) {
		var out bytes.Buffer
		command := append([]string{"--server", tracker.URL, "--as", "pat", "publish", "--workstream", "example", "--name", "notion", "--"}, child...)
		code := cli.Run(t.Context(), append(command, extra...), &out, &out)
		return out.String(), code
	}, func() api.PublishBatch { lock.Lock(); defer lock.Unlock(); return batch }
}

func TestNotionPublishParentCommitsPendingAfterAppliedFailure(t *testing.T) {
	var lock sync.Mutex
	live, patches := "ready", 0
	url := notionServer(t, func(w http.ResponseWriter, r *http.Request) {
		lock.Lock()
		defer lock.Unlock()
		switch r.Method + " " + r.URL.Path {
		case "GET /data_sources/" + notionSource:
			fmt.Fprint(w, notionSchema)
		case "GET /pages/" + notionPage:
			fmt.Fprint(w, notionRow(notionPage, live))
		case "PATCH /pages/" + notionPage:
			patches++
			data, _ := io.ReadAll(r.Body)
			if !bytes.Contains(data, []byte(`"id":"progress"`)) {
				t.Errorf("unexpected patch: %s", data)
			}
			live = "progress"
			connection, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				w.WriteHeader(500)
				return
			}
			_ = connection.Close()
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			w.WriteHeader(404)
		}
	})
	run, state := notionParent(t, url, api.PublishBatch{Workstream: "example", Publisher: "notion", Cursor: 7, Transitions: []flow.Transition{notionTransition(notionPage, "claimed")}})
	if out, code := run(); code != 1 || !strings.Contains(out, "cursor stays at 7") {
		t.Fatal(code, out)
	}
	pending := state()
	if pending.Cursor != 7 || !bytes.Contains(pending.State, []byte(`"t":`)) {
		t.Fatal(pending)
	}
	if out, code := run(); code != 0 || strings.Contains(out, "left alone") || strings.Contains(out, "set notion:") {
		t.Fatal(code, out)
	}
	committed := state()
	lock.Lock()
	defer lock.Unlock()
	if patches != 1 || committed.Cursor != 8 || bytes.Contains(committed.State, []byte(`"t":`)) {
		t.Fatal(patches, committed)
	}
}

func TestNotionPublishParentSkipEscapeAtStateLimit(t *testing.T) {
	var lock sync.Mutex
	var requests []string
	url := notionServer(t, func(w http.ResponseWriter, r *http.Request) {
		lock.Lock()
		defer lock.Unlock()
		requests = append(requests, r.URL.String())
		switch r.Method + " " + r.URL.Path {
		case "GET /data_sources/" + notionSource:
			fmt.Fprint(w, notionSchema)
		case "GET /pages/" + notionPage:
			w.WriteHeader(404)
		case "GET /pages/" + notionOther:
			fmt.Fprint(w, notionRow(notionOther, "progress"))
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			w.WriteHeader(404)
		}
	})
	pageKey := strings.ReplaceAll(notionPage, "-", "")
	progress := sha256.Sum256([]byte("progress"))
	target := fmt.Sprintf("%x", progress[:6])
	entries := map[string]any{
		pageKey:                                  map[string]any{"q": math.MaxInt64, "s": "aaaaaaaaaaaa", "b": "bbbbbbbbbbbb", "t": target},
		strings.ReplaceAll(notionOther, "-", ""): map[string]any{"q": math.MaxInt64, "s": target},
	}
	for index := 4; index < 1002; index++ {
		entries[fmt.Sprintf("%032x", index)] = map[string]any{"q": math.MaxInt64, "s": "aaaaaaaaaaaa"}
	}
	ring := make([]any, 20)
	for index := range ring {
		ring[index] = map[string]any{"q": math.MaxInt64, "p": fmt.Sprintf("%032x", index+4), "k": "foreign"}
	}
	initial, err := json.Marshal(map[string]any{"v": 1, "ds": strings.ReplaceAll(notionSource, "-", ""), "seq": 7, "done": math.MaxInt, "p": entries, "r": ring})
	if err != nil {
		t.Fatal(err)
	}
	run, state := notionParent(t, url, api.PublishBatch{Workstream: "example", Publisher: "notion", Cursor: 7, State: initial, Transitions: []flow.Transition{notionTransition("", "claimed"), notionTransition(notionPage, "claimed"), notionTransition(notionOther, "claimed")}})
	if out, code := run(); code != 1 || !strings.Contains(out, "--skip-page") || !strings.Contains(out, notionPage) {
		t.Fatal(code, out)
	}
	first := state()
	if first.Cursor != 7 || bytes.Equal(first.State, initial) || !bytes.Contains(first.State, []byte(`"t":`)) {
		t.Fatal("failed round did not commit progress and preserve pending")
	}
	lock.Lock()
	requests = nil
	lock.Unlock()
	if out, code := run("--skip-page", "NOTION:"+strings.ToUpper(pageKey)); code != 0 || !strings.Contains(out, "skipped notion:"+notionPage) {
		t.Fatal(code, out)
	}
	last := state()
	var payload struct {
		Pages map[string]struct {
			Status string `json:"s"`
			Target string `json:"t"`
			Base   string `json:"b"`
		} `json:"p"`
		Ring []struct {
			Page string `json:"p"`
			Kind string `json:"k"`
		} `json:"r"`
	}
	if err := json.Unmarshal(last.State, &payload); err != nil || last.Cursor != 8 || len(last.State) > flow.MaxPublisherState || len(payload.Pages) != 1000 || len(payload.Ring) != 20 {
		t.Fatal(err, last.Cursor, len(last.State), len(payload.Pages), len(payload.Ring))
	}
	if entry := payload.Pages[pageKey]; entry.Status != target || entry.Base != "" || entry.Target != "" || payload.Ring[19].Page != pageKey || payload.Ring[19].Kind != "skip" {
		t.Fatal(entry, payload.Ring[19])
	}
	lock.Lock()
	defer lock.Unlock()
	if len(requests) != 2 || !strings.HasSuffix(requests[1], notionOther) || strings.Contains(strings.Join(requests, " "), notionPage) {
		t.Fatal(requests)
	}
}

func TestNotionPublishCLIFlagsAndHelp(t *testing.T) {
	t.Setenv("METRONOME_PUBLISHER_STATE", "")
	url := notionServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/data_sources/"+notionSource {
			t.Errorf("unexpected path: %s", r.URL)
			w.WriteHeader(404)
			return
		}
		fmt.Fprint(w, notionSchema)
	})
	t.Setenv("NOTION_TOKEN", notionToken)
	base := []string{"notion", "publish", "--database", notionSource, "--token-env", "NOTION_TOKEN"}
	for _, extra := range [][]string{{"--skip-page", "bad"}, {"--map", "unknown=Done"}, {"--token-env", "bad-name"}} {
		var out bytes.Buffer
		if code := cli.RunWithDeps(t.Context(), append(base, extra...), &out, &out, cli.Deps{NotionBaseURL: url}); code != 2 {
			t.Fatal(code, out.String())
		}
	}
	var out bytes.Buffer
	if code := cli.RunWithDeps(t.Context(), append(base, "--map", "planning=In progress"), &out, &out, cli.Deps{NotionBaseURL: url, Stdin: strings.NewReader("not JSON")}); code != 1 || !strings.Contains(out.String(), "planning is mapped without ready") {
		t.Fatal(code, out.String())
	}
	out.Reset()
	args := append(base, "--map", "claimed=", "--map", "planning=In progress", "--map", "ready=Ready", "--skip-page", strings.ToUpper(notionPage))
	record, err := json.Marshal(notionTransition(notionOther, "claimed"))
	if err != nil {
		t.Fatal(err)
	}
	if code := cli.RunWithDeps(t.Context(), args, &out, &out, cli.Deps{NotionBaseURL: url, Stdin: bytes.NewReader(record)}); code != 0 || !strings.Contains(out.String(), "did not match") || !strings.Contains(out.String(), "publisher state is not persisted; use metronome publish") {
		t.Fatal(code, out.String())
	}
	out.Reset()
	if code := cli.Run(t.Context(), []string{"help"}, &out, &out); code != 0 || !strings.Contains(out.String(), "notion items") || !strings.Contains(out.String(), "notion publish") || !strings.Contains(out.String(), "--after-property") || !strings.Contains(out.String(), "--context-properties NAME,...") {
		t.Fatal(code, out.String())
	}
}

func TestNotionPublishHelpWarnsAboutScheduledSkips(t *testing.T) {
	for _, args := range [][]string{{"help"}, {"notion", "publish", "--help"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			var out, stderr bytes.Buffer
			code := cli.Run(t.Context(), args, &out, &stderr)
			if code != 0 || stderr.Len() != 0 {
				t.Fatalf("help exited %d: %s", code, stderr.String())
			}
			if !strings.Contains(out.String(), "--skip-page ID: one-off") || !strings.Contains(out.String(), "do not leave in scheduled commands") {
				t.Fatal("help does not warn about scheduled skips")
			}
		})
	}
}

func TestNotionPublishReplacingMap(t *testing.T) {
	for _, tc := range []struct {
		name       string
		flags      []string
		transition string
		status     bool
		linkOnly   bool
	}{
		{"empty replacement links only", nil, "claimed", false, true},
		{"map before no defaults", []string{"--map=claimed=Doing", "--no-default-map"}, "claimed", true, false},
		{"map after no defaults", []string{"--no-default-map", "--map=claimed=Doing"}, "claimed", true, false},
		{"unmapped under replacement", []string{"--map=claimed=Doing", "--no-default-map"}, "submitted", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var patches atomic.Int32
			url := notionServer(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /data_sources/" + notionSource:
					fmt.Fprint(w, `{"object":"data_source","properties":{"Links":{"id":"links_id","type":"rich_text"},"Status":{"id":"status_id","type":"status","status":{"options":[{"id":"ready","name":"Ready"},{"id":"doing-option","name":"Doing"}]}}}}`)
				case "GET /pages/" + notionPage:
					fmt.Fprint(w, notionRow(notionPage, "ready"))
				case "GET /pages/" + notionPage + "/properties/links_id":
					fmt.Fprint(w, notionList(""))
				case "PATCH /pages/" + notionPage:
					patches.Add(1)
					body, _ := io.ReadAll(r.Body)
					want := `{"properties":{"status_id":{"status":{"id":"doing-option"}}}}`
					if tc.linkOnly {
						want = `{"properties":{"links_id":{"rich_text":[{"type":"text","text":{"content":"acme/app#12","link":{"url":"https://github.com/acme/app/pull/12"}}}]}}}`
					}
					if string(body) != want {
						t.Errorf("PATCH = %s, want %s", body, want)
					}
					fmt.Fprint(w, notionRow(notionPage, "ready"))
				default:
					t.Errorf("unexpected Notion request: %s %s", r.Method, r.URL)
					w.WriteHeader(404)
				}
			})
			record := notionTransition(notionPage, tc.transition)
			flags := tc.flags
			if tc.linkOnly {
				record.PR = &flow.TransitionPR{Repo: "acme/app", Number: 12}
				cfg, err := instance.Parse(strings.NewReader(`{"version":1,"connectors":[{"name":"example-notion","kind":"notion","databases":["` + notionSource + `"],"token_env":"NOTION_TOKEN","publish":true,"status_map":{}}]}`))
				if err != nil {
					t.Fatal(err)
				}
				policy, err := cfg.LoopPolicy(nil)
				if err != nil {
					t.Fatal(err)
				}
				source, err := policy.ResolveSource("example", "notion", "example-notion", map[string]string{
					"database": notionSource, "ready_statuses": "Ready", "owner": "owner", "links_property": "Links",
				})
				if err != nil || len(source.Publish) != 6 {
					t.Fatalf("empty status_map profile resolution: %+v, %v", source, err)
				}
				flags = source.Publish[4:]
			}
			run, state := notionParent(t, url, api.PublishBatch{Workstream: "example", Publisher: "notion", Cursor: 7, Transitions: []flow.Transition{record}})
			if output, code := run(flags...); code != 0 || state().Cursor != record.Seq {
				t.Fatalf("publish = %d: %s", code, output)
			}
			count := int32(0)
			if tc.status || tc.linkOnly {
				count = 1
			}
			if patches.Load() != count {
				t.Fatalf("PATCH count = %d, want %d", patches.Load(), count)
			}
		})
	}
}
