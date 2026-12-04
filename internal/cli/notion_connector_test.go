package cli_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/supervise"
)

const notionBearerEnv = "ACME_NOTION_BEARER"

func notionConnector(publish bool) instance.Connector {
	return instance.Connector{Name: "notion-profile", Kind: "notion", Databases: []string{notionSource}, TokenEnv: notionBearerEnv, Publish: publish}
}

func TestServeRefusedNotionProfileKeepsEnvironment(t *testing.T) {
	t.Setenv(notionBearerEnv, notionToken)
	t.Setenv("EXAMPLE_VALIDATION_TOKEN", "example-sensitive-option")
	dir := t.TempDir()
	config := filepath.Join(dir, "config.json")
	for _, tc := range []struct {
		name     string
		profiles []instance.Connector
		extra    []string
		want     string
	}{
		{"invalid profile", []instance.Connector{notionConnector(false), {Name: "bad", Kind: "notion", Databases: []string{notionSource}, TokenEnv: "METRONOME_TOKEN"}}, nil, "invalid Notion token environment name"},
		{"runtime policy veto", []instance.Connector{{Name: "notion-profile", Kind: "notion", Databases: []string{notionSource}, TokenEnv: notionBearerEnv,
			Publish: true, StatusMap: map[string]string{"claimed": "example-sensitive-option"}}}, nil, "invalid Notion status_map entry"},
		{"database environment collision", []instance.Connector{notionConnector(false)}, []string{"--db-env", notionBearerEnv}, "cannot also be used by --db-env"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, err := json.Marshal(instance.Config{Version: 1, Connectors: tc.profiles})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(config, body, 0600); err != nil {
				t.Fatal(err)
			}
			before := os.Environ()
			var output bytes.Buffer
			if code := cli.Run(t.Context(), append([]string{"serve", "--config", config}, tc.extra...), &output, &output); code == 0 || !strings.Contains(output.String(), tc.want) {
				t.Fatalf("serve = %d: %s", code, output.String())
			}
			if !slices.Equal(before, os.Environ()) || os.Getenv(notionBearerEnv) != notionToken {
				t.Fatal("refused configuration changed the environment")
			}
		})
	}
}

func notionAddSource(t *testing.T, client api.Client) {
	t.Helper()
	runLoopCLI(t, client, 0, "source", "add", "default", "notion", "--command", "notion-profile", "--every", "60ms",
		"--param", "database="+notionSource, "--param", "ready_statuses=Ready", "--param", "owner=owner")
}

func notionGet[Result any](t *testing.T, client api.Client, path string) Result {
	t.Helper()
	var result Result
	if err := client.Get(t.Context(), path, &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func notionPost(t *testing.T, client api.Client, path string, body any) flow.Result {
	t.Helper()
	var result flow.Result
	if err := client.Post(t.Context(), path, "", body, &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func notionPlanItem(t *testing.T, client api.Client, item string) {
	t.Helper()
	notionPost(t, client, "/v1/plan/start", api.PlanStartRequest{Workstream: "default", ItemID: item})
	planner := client
	planner.Actor = "planner"
	notionPost(t, planner, "/v1/items/"+item+"/plan/propose", api.ProposeRequest{Slices: []flow.SliceSpec{{Title: "Example", Repo: "acme/app"}}})
	notionPost(t, client, "/v1/items/"+item+"/plan/approve", api.ApproveRequest{})
}

func TestServePairedNotionSource(t *testing.T) {
	for _, paired := range []bool{true, false} {
		t.Run(fmt.Sprintf("publish=%t", paired), func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("METRONOME_TEST_HELPER", "1")
			t.Setenv("GORACE", "atexit_sleep_ms=0")
			t.Setenv(notionBearerEnv, notionToken)
			var lock sync.Mutex
			var patches []string
			var pageGets int
			live := "ready"
			url := notionServer(t, func(w http.ResponseWriter, r *http.Request) {
				lock.Lock()
				defer lock.Unlock()
				switch r.Method + " " + r.URL.Path {
				case "GET /data_sources/" + notionSource:
					fmt.Fprint(w, strings.Replace(notionSchema, `{"id":"progress","name":"In progress"}`, `{"id":"progress","name":"In progress"},{"id":"doing-option","name":"Doing"}`, 1))
				case "POST /data_sources/" + notionSource + "/query":
					fmt.Fprint(w, notionList(notionRow(notionPage, live)))
				case "GET /pages/" + notionPage + "/properties/title", "GET /blocks/" + notionPage + "/children":
					fmt.Fprint(w, notionList(""))
				case "GET /pages/" + notionPage:
					pageGets++
					fmt.Fprint(w, notionRow(notionPage, live))
				case "PATCH /pages/" + notionPage:
					body, _ := io.ReadAll(r.Body)
					patches = append(patches, r.URL.Path+" "+string(body))
					live = "doing-option"
					fmt.Fprint(w, notionRow(notionPage, live))
				default:
					t.Errorf("unexpected Notion request: %s %s", r.Method, r.URL)
					w.WriteHeader(404)
				}
			})
			t.Setenv("METRONOME_TEST_NOTION_URL", url)
			profile := notionConnector(paired)
			if paired {
				profile.StatusMap = map[string]string{"claimed": "Doing"}
			}
			data := map[string]any{"version": 1, "actor": "owner", "connectors": []instance.Connector{profile},
				"workstreams": []any{map[string]any{"name": "default", "owners": []string{"owner"}}}}
			client, log, _ := startStoredLoopService(t, filepath.Join(dir, "test.db"), filepath.Join(dir, "config.json"), data,
				cli.Deps{Self: []string{os.Args[0], "notion-metronome"}})
			notionAddSource(t, client)
			var item flow.Item
			waitFor(t, func() bool {
				for _, incoming := range notionGet[api.Board](t, client, "/v1/board").Items {
					if incoming.Ref == "notion:"+notionPage && incoming.Status == flow.ItemReady {
						item = incoming
						return true
					}
				}
				return false
			})
			const sourcePath = "/v1/workstreams/default/sources"
			stored := notionGet[[]flow.StoredSource](t, client, sourcePath)
			if len(stored) != 1 || stored[0].Paired != paired {
				t.Fatalf("stored source: %+v", stored)
			}
			if !paired {
				board := notionGet[api.Board](t, client, "/v1/board")
				if len(board.Loops) != 1 || board.Loops[0].Kind != "intake" || strings.Contains(log.String(), "stored publish") {
					t.Fatalf("intake only started more than intake: %+v", board.Loops)
				}
				return
			}
			notionPlanItem(t, client, item.ID)
			claim := notionPost(t, client, "/v1/claims", api.ClaimRequest{Workstream: "default", RunnerID: "team", SliceID: item.ID + ".1"})
			var run string
			var claimSeq int64
			for _, event := range claim.Events {
				if event.Type == flow.EvSliceClaimed {
					var payload struct {
						RunID string `json:"run_id"`
					}
					if err := json.Unmarshal(event.Data, &payload); err != nil {
						t.Fatal(err)
					}
					run, claimSeq = payload.RunID, event.Seq
				}
			}
			if run == "" || claimSeq == 0 {
				t.Fatal("no claim event")
			}
			advance := func(seq int64) json.RawMessage {
				t.Helper()
				var state json.RawMessage
				waitFor(t, func() bool {
					for _, event := range notionGet[[]flow.Event](t, client, "/v1/events") {
						if event.Type != flow.EvPublisherAdvanced {
							continue
						}
						var payload struct {
							Target string `json:"source_target"`
							Seq    int64
							State  json.RawMessage
						}
						if err := json.Unmarshal(event.Data, &payload); err != nil {
							t.Fatal(err)
						}
						if payload.Target == "notion "+notionSource && payload.Seq == seq {
							state = payload.State
							return true
						}
					}
					return false
				})
				return state
			}
			var committed struct {
				Seq   int64
				Pages map[string]struct {
					Seq int64 `json:"q"`
				} `json:"p"`
			}
			if err := json.Unmarshal(advance(claimSeq), &committed); err != nil || committed.Seq != claimSeq || committed.Pages[strings.ReplaceAll(notionPage, "-", "")].Seq != claimSeq {
				t.Fatalf("claim state = %+v, %v; want sequence %d for claimed page", committed, err, claimSeq)
			}
			lock.Lock()
			writes, gets := slices.Clone(patches), pageGets
			lock.Unlock()
			if want := []string{`/pages/` + notionPage + ` {"properties":{"status_id":{"status":{"id":"doing-option"}}}}`}; !slices.Equal(writes, want) {
				t.Fatalf("claim PATCHes = %v, want %v", writes, want)
			}
			result := notionPost(t, client, "/v1/runs/"+run+"/submit", api.SubmitRequest{Branch: "example/work"})
			for _, event := range result.Events {
				if event.Type == flow.EvRunClosed {
					advance(event.Seq)
					lock.Lock()
					defer lock.Unlock()
					if !slices.Equal(patches, writes) || pageGets != gets {
						t.Fatal("unmapped submitted transition touched the page")
					}
					return
				}
			}
			t.Fatal("no submitted event")
		})
	}
}

func TestServeNotionMissingToken(t *testing.T) {
	const missing = "Notion token environment variable is empty or unset"
	for _, tc := range []struct {
		name, env, value, diagnostic string
		unset                        bool
	}{
		{"empty", notionBearerEnv, "", missing, false},
		{"unset", notionBearerEnv, "", missing, true},
		{"whitespace", notionBearerEnv, " ", missing, false},
		{"whitespace in a recognized secret variable", "ACME_NOTION_TOKEN", "        ", missing, false},
		{"seven-byte bearer", notionBearerEnv, "acme123", "Notion token environment variable must contain at least 8 bytes", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(tc.env, tc.value)
			if tc.unset {
				if err := os.Unsetenv(tc.env); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("METRONOME_TEST_HELPER", "1")
			t.Setenv("GORACE", "atexit_sleep_ms=0")
			var requests atomic.Int32
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if tc.value != "" && r.Header.Get("Authorization") == "Bearer "+tc.value {
					t.Error("unsupported bearer was sent on the wire")
				}
				w.WriteHeader(http.StatusUnauthorized)
			}))
			t.Cleanup(provider.Close)
			t.Setenv("METRONOME_TEST_NOTION_URL", provider.URL)
			dir := t.TempDir()
			profile := notionConnector(true)
			profile.TokenEnv = tc.env
			data := map[string]any{"version": 1, "actor": "owner", "connectors": []instance.Connector{profile},
				"workstreams": []any{map[string]any{"name": "default", "owners": []string{"owner"}}}}
			client, _, stop := startStoredLoopService(t, filepath.Join(dir, "test.db"), filepath.Join(dir, "config.json"), data,
				cli.Deps{Self: []string{os.Args[0], "notion-metronome"}})
			if value, present := os.LookupEnv(tc.env); present == tc.unset || value != tc.value {
				t.Fatal("serve changed the in-process token variable")
			}
			runLoopCLI(t, client, 0, "source", "add", "default", "notion", "--command", profile.Name, "--every", "60ms",
				"--param", "database="+notionSource, "--param", "ready_statuses=Ready", "--param", "owner=owner", "--param", "status_property=Status        Name")
			waitFor(t, func() bool {
				if requests.Load() != 0 {
					t.Fatal("source with an unsupported bearer contacted Notion")
				}
				loops := notionGet[api.Board](t, client, "/v1/board").Loops
				return len(loops) == 2 && !slices.ContainsFunc(loops, func(loop supervise.LoopStatus) bool {
					return loop.State != "stopped" || loop.LastError != tc.diagnostic
				})
			})
			stop()
			if requests.Load() != 0 {
				t.Fatal("disabled source contacted Notion")
			}
		})
	}
}

func TestServeNotionTokenIsolation(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(notionBearerEnv, notionToken)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("EXAMPLE_CAPTURE_DIR", dir)
	capture := `{
	  env | sed -n '/^ACME_NOTION_BEARER=/p; /` + notionToken + `/p'
  printf 'checked\n'
} > "$EXAMPLE_CAPTURE_DIR/$1.tmp"
mv "$EXAMPLE_CAPTURE_DIR/$1.tmp" "$EXAMPLE_CAPTURE_DIR/$1.env"
`
	writeScript := func(name, content string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+content), 0700); err != nil {
			t.Fatal(err)
		}
		return path
	}
	writeScript("gh", `set -- gh`+"\n"+capture+`printf 'gh diagnostic %s\n' '`+notionToken+`' >&2; exit 1`)
	register := writeScript("registered", `set -- registered`+"\n"+capture+`printf '%s\n' '{"items":[{"ref":"example-1","title":"Example","owner":"owner"},{"ref":"example-2","title":"Other","owner":"owner"}]}'`)
	notify := writeScript("notify", `set -- notify`+"\n"+capture+`exit 1`)
	runner := writeScript("runner", `set -- runner`+"\n"+capture+`printf '%s\n' example/work > "$METRONOME_BRANCH_FILE"`)
	self := writeScript("notion-child", `
printf 'notion %s diagnostic %s\n' "$2" "$ACME_NOTION_BEARER" >&2
case "$2" in
items)
  printf '{"items":[{"ref":"notion:`+notionPage+`","title":"Example","owner":"owner"}]}\n'
  ;;
publish)
  printf '{"value":"\\u006e%s"}\n' "${ACME_NOTION_BEARER#n}" > "$METRONOME_PUBLISHER_STATE"
  exit 1
  ;;
esac`)
	data := map[string]any{"version": 1, "actor": "owner", "connectors": []instance.Connector{notionConnector(true)},
		"commands": []instance.RegisteredCommand{
			{Name: "registered", Kind: "intake", Command: []string{register}},
			{Name: "worker", Kind: "dispatch", Command: []string{runner}},
		},
		"github_poll": map[string]any{"every": "1h", "adopt_repos": []string{"acme/app"}},
		"workstreams": []any{map[string]any{"name": "default", "owners": []string{"owner"}, "adopt_label": "example",
			"notify": map[string]any{"every": "40ms", "command": []string{notify}}}}}
	client, log, stop := startStoredLoopService(t, filepath.Join(dir, "test.db"), filepath.Join(dir, "config.json"), data, cli.Deps{Self: []string{self}})
	if os.Getenv(notionBearerEnv) != notionToken {
		t.Fatal("serve changed the in-process Notion token variable")
	}
	standalone := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+notionToken {
			t.Error("concurrent standalone command lost its environment credential")
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"items":[]}`)
	}))
	defer standalone.Close()
	if code := cli.Run(t.Context(), []string{"http", "items", "--url=" + standalone.URL, "--allow-prefix=" + standalone.URL + "/", "--token-env=" + notionBearerEnv}, io.Discard, io.Discard); code != 0 {
		t.Fatalf("concurrent standalone command exited %d", code)
	}
	notionAddSource(t, client)
	runLoopCLI(t, client, 0, "source", "add", "default", "registered", "--command", "registered", "--every", "1h")
	items := map[string]string{}
	waitFor(t, func() bool {
		for _, item := range notionGet[api.Board](t, client, "/v1/board").Items {
			items[item.Ref] = item.ID
		}
		return len(items) == 3
	})
	runLoopCLI(t, client, 0, "ask", "--item", items["example-2"], "--type", "answer", "--question", "Example?")
	notionPlanItem(t, client, items["example-1"])
	dispatcher := flow.DefaultDispatcherSpec()
	dispatcher.Name, dispatcher.Command, dispatcher.Runner = "probe", "worker", "example"
	notionPost(t, client, "/v1/workstreams/default/dispatchers", dispatcher)
	waitFor(t, func() bool {
		_, err := os.Stat(filepath.Join(dir, "runner.env"))
		return err == nil
	})
	runLoopCLI(t, client, 0, "dispatcher", "remove", "default", dispatcher.Name)
	waitFor(t, func() bool {
		return !slices.ContainsFunc(notionGet[api.Board](t, client, "/v1/board").Loops, func(loop supervise.LoopStatus) bool {
			return loop.Name == "stored dispatch default/"+dispatcher.Name
		})
	})
	notionPlanItem(t, client, items["notion:"+notionPage])
	notionPost(t, client, "/v1/claims", api.ClaimRequest{RunnerID: "example", SliceID: items["notion:"+notionPage] + ".1"})
	waitFor(t, func() bool {
		board := notionGet[api.Board](t, client, "/v1/board")
		var pollRedacted, publisherRefused bool
		for _, loop := range board.Loops {
			pollRedacted = pollRedacted || (loop.Name == "github poll" && strings.Contains(loop.LastError, "gh diagnostic [redacted]"))
			publisherRefused = publisherRefused || (loop.Name == "stored publish default/notion" && strings.Contains(loop.LastError, "publisher state contains the configured bearer token; cursor stays at 0"))
			if strings.Contains(loop.LastError, notionToken) {
				t.Fatal("loop health contains the Notion bearer")
			}
		}
		return pollRedacted && publisherRefused && strings.Contains(log.String(), "notion publish diagnostic [redacted]") &&
			strings.Contains(log.String(), "notion items diagnostic [redacted]")
	})
	probe := notionGet[map[string]any](t, client, "/healthz")
	if data, err := json.Marshal(probe); err != nil || probe["status"] != "ok" || bytes.Contains(data, []byte(notionToken)) {
		t.Fatal("unexpected health probe")
	}
	waitFor(t, func() bool {
		data, _ := os.ReadFile(filepath.Join(dir, "notify.env"))
		return bytes.Contains(data, []byte("checked\n"))
	})
	for _, event := range notionGet[[]flow.Event](t, client, "/v1/events") {
		if event.Type == flow.EvPublisherAdvanced {
			t.Fatal("publisher committed a cursor or state after exposing its bearer")
		}
	}
	stop()
	if os.Getenv(notionBearerEnv) != notionToken {
		t.Fatal("serve changed the Notion token")
	}
	for _, name := range []string{"registered", "runner", "notify", "gh"} {
		data, err := os.ReadFile(filepath.Join(dir, name+".env"))
		if err != nil || string(data) != "checked\n" {
			t.Errorf("%s did not run with a clean environment: %v", name, err)
		}
	}
	if strings.Contains(log.String(), notionToken) {
		t.Fatal("child stderr disclosed the Notion bearer")
	}
}

func TestServeNotionRefusesBearerInIntake(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(notionBearerEnv, notionToken)
	data := map[string]any{"version": 1, "actor": "owner", "connectors": []instance.Connector{notionConnector(false)},
		"workstreams": []any{map[string]any{"name": "default", "owners": []string{"owner"}}}}
	client, log, _ := startStoredLoopService(t, filepath.Join(dir, "test.db"), filepath.Join(dir, "config.json"), data,
		cli.Deps{Self: []string{"sh", "-c", `printf '{"items":[{"ref":"notion:` + notionPage + `","title":"%s","owner":"owner"}]}\n' "$ACME_NOTION_BEARER"`}})
	notionAddSource(t, client)
	waitFor(t, func() bool {
		board := notionGet[api.Board](t, client, "/v1/board")
		if len(board.Items) != 0 {
			t.Fatal("intake synced output containing the bearer")
		}
		return len(board.Loops) == 1 && board.Loops[0].LastError == "source output contains the configured bearer token; nothing synced"
	})
	if strings.Contains(log.String(), notionToken) {
		t.Fatal("intake diagnostics disclosed the bearer")
	}
}
