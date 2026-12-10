package cli_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
)

const notionSource = "00000000-0000-0000-0000-000000000001"
const notionPage = "00000000-0000-0000-0000-000000000002"
const notionOther = "00000000-0000-0000-0000-000000000003"
const notionToken = "notion_test_private_token_value"
const notionSchema = `{"object":"data_source","properties":{"Name":{"id":"title","type":"title"},"People":{"id":"people_id","type":"people"},"Status":{"id":"status_id","type":"status","status":{"options":[{"id":"ready","name":"Ready"},{"id":"progress","name":"In progress"},{"id":"done","name":"Done"}]}}}}`

func notionList(items string) string {
	return `{"object":"list","results":[` + items + `],"has_more":false,"next_cursor":null}`
}

func notionRow(id, status string) string {
	names := map[string]string{"ready": "Ready", "progress": "In progress", "done": "Done"}
	return fmt.Sprintf(`{"object":"page","id":%q,"created_time":"2026-12-03T00:00:00Z","parent":{"type":"data_source_id","data_source_id":%q},"properties":{"Status":{"id":"status_id","type":"status","status":{"id":%q,"name":%q}}}}`, id, notionSource, status, names[status])
}

func notionServer(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+notionToken || r.Header.Get("Notion-Version") != "2025-09-03" {
			t.Error("incorrect Notion request headers")
		}
		w.Header().Set("Content-Type", "application/json")
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func TestNotionItemsCLIUsageAndTokenRedaction(t *testing.T) {
	t.Setenv("METRONOME_ITEMS", "")
	const tokenEnv = "EXAMPLE_KEY"
	base := []string{"notion", "items", "--database", notionSource}
	for _, tt := range []struct {
		name string
		args []string
		code int
		want string
	}{
		{"ready required", nil, 2, "--ready-statuses"},
		{"owner required", []string{"--ready-statuses", "Ready"}, 2, "--owner"},
		{"invalid env", []string{"--ready-statuses", "Ready", "--owner", "pat", "--token-env", "bad-name"}, 2, "environment name"},
		{"empty env", []string{"--ready-statuses", "Ready", "--owner", "pat", "--token-env", "EMPTY_KEY"}, 1, "empty or unset"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var out, notes bytes.Buffer
			code := cli.RunWithDeps(t.Context(), append(base, tt.args...), &out, &notes, cli.Deps{Getenv: func(string) string { return "" }})
			if code != tt.code || out.Len() != 0 || !strings.Contains(notes.String(), tt.want) {
				t.Fatal(code, out.String(), notes.String())
			}
		})
	}
	var fail atomic.Bool
	url := notionServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/data_sources/" + notionSource:
			fmt.Fprint(w, notionSchema)
		case "/data_sources/" + notionSource + "/query":
			fmt.Fprint(w, notionList(notionRow(notionPage, "ready")))
		case "/pages/" + notionPage + "/properties/title":
			if fail.Load() {
				w.WriteHeader(400)
				fmt.Fprintf(w, `{"code":%q,"message":%q}`, notionToken, notionToken)
				return
			}
			fmt.Fprint(w, notionList(fmt.Sprintf(`{"object":"property_item","type":"title","title":{"plain_text":%q}}`, notionToken)))
		case "/blocks/" + notionPage + "/children":
			fmt.Fprint(w, notionList(""))
		default:
			t.Errorf("unexpected %s", r.URL)
			w.WriteHeader(404)
		}
	})
	args := append(base, "--ready-statuses", "Ready", "--owner", notionToken, "--token-env", tokenEnv)
	deps := cli.Deps{NotionBaseURL: url, Getenv: func(name string) string {
		if name == tokenEnv {
			return notionToken
		}
		return ""
	}}
	for _, round := range []bool{false, true} {
		fail.Store(round)
		var out, notes bytes.Buffer
		code := cli.RunWithDeps(t.Context(), args, &out, &notes, deps)
		if strings.Contains(out.String()+notes.String(), notionToken) {
			t.Fatal("Notion token leaked")
		}
		if round {
			if code != 1 || out.Len() != 0 || !strings.Contains(notes.String(), "400") {
				t.Fatal(code, out.String(), notes.String())
			}
		} else if code != 0 || !strings.Contains(out.String(), "[redacted]") {
			t.Fatal(code, out.String(), notes.String())
		}
	}
}

func TestNotionIntakeCommandOwnerAndEmptyMirror(t *testing.T) {
	var empty atomic.Bool
	url := notionServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/data_sources/" + notionSource:
			fmt.Fprint(w, notionSchema)
		case "/data_sources/" + notionSource + "/query":
			row := ""
			if !empty.Load() {
				row = notionRow(notionPage, "ready")
			}
			fmt.Fprint(w, notionList(row))
		case "/pages/" + notionPage + "/properties/title":
			fmt.Fprint(w, notionList(`{"object":"property_item","type":"title","title":{"plain_text":"Assigned page"}}`))
		case "/pages/" + notionPage + "/properties/people_id":
			fmt.Fprint(w, notionList(`{"object":"property_item","type":"people","people":{"object":"user","type":"person","person":{"email":"Owner@EXAMPLE.COM"}}}`))
		case "/blocks/" + notionPage + "/children":
			fmt.Fprint(w, notionList(""))
		default:
			t.Errorf("unexpected %s", r.URL)
			w.WriteHeader(404)
		}
	})
	t.Setenv("METRONOME_TEST_NOTION_URL", url)
	t.Setenv("NOTION_TOKEN", notionToken)
	child := helper(t, "notion-metronome", "notion", "items", "--database", notionSource, "--token-env", "NOTION_TOKEN", "--ready-statuses", "Ready", "--done-statuses", "Done", "--owner-property", "People")
	args := append([]string{"intake", "--workstream", "default", "--"}, child...)
	e := newEnv(t)
	e.ok("pat", args...)
	items := e.board().Items
	if len(items) != 1 || items[0].Ref != "notion:"+notionPage || items[0].Title != "Assigned page" || items[0].Owner != "owner@example.com" || items[0].Status != flow.ItemReady {
		t.Fatal(items)
	}
	var fallbackOut, fallbackNotes bytes.Buffer
	fallbackArgs := []string{"notion", "items", "--database", notionSource, "--ready-statuses", "Ready", "--owner", "Pat.Lee@example.com", "--token-env", "NOTION_TOKEN"}
	fallbackCode := cli.RunWithDeps(t.Context(), fallbackArgs, &fallbackOut, &fallbackNotes, cli.Deps{NotionBaseURL: url})
	var fallback struct{ Items []flow.BacklogItem }
	if err := json.Unmarshal(fallbackOut.Bytes(), &fallback); err != nil || fallbackCode != 0 || len(fallback.Items) != 1 || fallback.Items[0].Owner != "Pat.Lee@example.com" || !fallback.Items[0].OwnerDefaulted {
		t.Fatal(fallbackCode, fallbackOut.String(), fallbackNotes.String(), err)
	}
	empty.Store(true)
	var out, notes bytes.Buffer
	code := cli.RunWithDeps(t.Context(), child[2:], &out, &notes, cli.Deps{NotionBaseURL: url})
	var result struct{ Items []flow.BacklogItem }
	if err := json.Unmarshal(out.Bytes(), &result); err != nil || code != 0 || result.Items == nil || len(result.Items) != 0 {
		t.Fatal(code, out.String(), notes.String(), err)
	}
	e.ok("pat", args...)
	items = e.board().Items
	if len(items) != 1 || items[0].Status != flow.ItemShelved {
		t.Fatal(items)
	}
}

func TestNotionItemsCLIBlockCompleteness(t *testing.T) {
	t.Setenv("NOTION_TOKEN", notionToken)
	t.Setenv("METRONOME_ITEMS", "")
	for _, tc := range []struct {
		name, response, wantError string
		status                    int
	}{
		{"HTTP error", "", "HTTP 403", 403},
		{"invalid JSON", "{", "invalid Notion JSON response", 200},
		{"wrong object", `{"object":"block","results":[],"has_more":false}`, "expected a Notion block list", 200},
		{"missing has_more", `{"object":"list","results":[]}`, "missing has_more", 200},
		{"missing cursor", `{"object":"list","results":[],"has_more":true}`, "next_cursor", 200},
		{"repeated cursor", `{"object":"list","results":[],"has_more":true,"next_cursor":"next"}`, "next_cursor", 200},
		{"incomplete status", `{"object":"list","results":[],"has_more":false,"request_status":{"type":"incomplete"}}`, "incomplete Notion request_status", 200},
		{"complete status", `{"object":"list","results":[],"has_more":false,"request_status":{"type":"complete"}}`, "", 200},
		{"no status", notionList(""), "", 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var blockReads int
			url := notionServer(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/data_sources/" + notionSource:
					fmt.Fprint(w, notionSchema)
				case "/data_sources/" + notionSource + "/query":
					fmt.Fprint(w, notionList(notionRow(notionPage, "ready")))
				case "/pages/" + notionPage + "/properties/title":
					fmt.Fprint(w, notionList(""))
				case "/blocks/" + notionPage + "/children":
					blockReads++
					if blockReads > 2 || (blockReads == 2 && r.URL.Query().Get("start_cursor") != "next") {
						t.Errorf("unexpected block request: %s", r.URL)
						w.WriteHeader(500)
						return
					}
					w.WriteHeader(tc.status)
					fmt.Fprint(w, tc.response)
				default:
					t.Errorf("unexpected path: %s", r.URL)
					w.WriteHeader(404)
				}
			})
			args := []string{"notion", "items", "--database", notionSource, "--ready-statuses", "Ready", "--owner", "pat", "--token-env", "NOTION_TOKEN"}
			var out, notes bytes.Buffer
			code := cli.RunWithDeps(t.Context(), args, &out, &notes, cli.Deps{NotionBaseURL: url})
			if tc.wantError == "" {
				if code != 0 || !strings.Contains(out.String(), "notion:"+notionPage) || notes.Len() != 0 {
					t.Fatal(code, out.String(), notes.String())
				}
			} else if code != 1 || out.Len() != 0 || !strings.Contains(notes.String(), tc.wantError) || strings.Contains(notes.String(), notionToken) {
				t.Fatal(code, out.String(), notes.String())
			}
			if tc.name == "repeated cursor" && blockReads != 2 {
				t.Fatal(blockReads)
			}
		})
	}
}

func TestNotionItemsCLIDetailsRedaction(t *testing.T) {
	const token = "tok-abcd"
	t.Setenv("NOTION_TOKEN", token)
	t.Setenv("METRONOME_ITEMS", "")
	for _, tc := range []struct{ name, text, want string }{
		{"redaction crosses cap", strings.Repeat(token+" ", 400), strings.TrimSpace(strings.Repeat("[redacted] ", 363)) + "…"},
		{"token straddles cap", strings.Repeat("界", 3994) + token, strings.Repeat("界", 3994) + "[reda…"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var parts []string
			runes := []rune(tc.text)
			for start := 0; start < len(runes); start += 1800 {
				parts = append(parts, fmt.Sprintf(`{"plain_text":%q}`, string(runes[start:min(start+1800, len(runes))])))
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer "+token || r.Header.Get("Notion-Version") != "2025-09-03" {
					t.Error("incorrect Notion request headers")
				}
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/data_sources/" + notionSource:
					fmt.Fprint(w, notionSchema)
				case "/data_sources/" + notionSource + "/query":
					fmt.Fprint(w, notionList(notionRow(notionPage, "ready")))
				case "/pages/" + notionPage + "/properties/title":
					fmt.Fprint(w, notionList(""))
				case "/blocks/" + notionPage + "/children":
					fmt.Fprint(w, notionList(`{"object":"block","type":"heading_1","heading_1":{"rich_text":[`+strings.Join(parts, ",")+`]}}`))
				default:
					t.Errorf("unexpected %s", r.URL)
					w.WriteHeader(404)
				}
			}))
			t.Cleanup(server.Close)
			args := []string{"notion", "items", "--database", notionSource, "--ready-statuses", "Ready", "--owner", "pat", "--token-env", "NOTION_TOKEN"}
			var out, notes bytes.Buffer
			code := cli.RunWithDeps(t.Context(), args, &out, &notes, cli.Deps{NotionBaseURL: server.URL})
			if strings.Contains(out.String()+notes.String(), "tok-a") {
				t.Fatal("Notion token or token prefix leaked")
			}
			var result struct{ Items []flow.BacklogItem }
			if err := json.Unmarshal(out.Bytes(), &result); code != 0 || err != nil || len(result.Items) != 1 {
				t.Fatal(code, notes.String(), err)
			}
			details := result.Items[0].Details
			if details != tc.want || utf8.RuneCountInString(details) > 4000 {
				t.Fatalf("unexpected capped details (%d runes)", utf8.RuneCountInString(details))
			}
		})
	}
}

func TestNotionItemsCLIAfterRedaction(t *testing.T) {
	const token = "deadbeef-cafe"
	const related = token + "-0000-0000-000000000005"
	const excluded = token + "-0000-0000-000000000006"
	t.Setenv("NOTION_TOKEN", token)
	t.Setenv("METRONOME_ITEMS", "")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token || r.Header.Get("Notion-Version") != "2025-09-03" {
			t.Error("incorrect Notion request headers")
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/data_sources/" + notionSource:
			fmt.Fprint(w, strings.TrimSuffix(notionSchema, "}}")+`,"Blocked":{"id":"after_id","type":"relation","relation":{"data_source_id":"`+notionSource+`"}}}}`)
		case "/data_sources/" + notionSource + "/query":
			fmt.Fprint(w, notionList(notionRow(notionPage, "ready")+","+notionRow(related, "ready")))
		case "/pages/" + notionPage + "/properties/after_id":
			fmt.Fprint(w, notionList(fmt.Sprintf(`{"object":"property_item","type":"relation","relation":{"id":%q}},{"object":"property_item","type":"relation","relation":{"id":%q}}`, related, excluded)))
		default:
			fmt.Fprint(w, notionList(""))
		}
	}))
	t.Cleanup(server.Close)
	args := []string{"notion", "items", "--database", notionSource, "--ready-statuses", "Ready", "--owner", "pat", "--token-env", "NOTION_TOKEN", "--after-property", "Blocked"}
	var out, notes bytes.Buffer
	code := cli.RunWithDeps(t.Context(), args, &out, &notes, cli.Deps{NotionBaseURL: server.URL})
	if strings.Contains(out.String()+notes.String(), token) {
		t.Fatal("Notion token leaked")
	}
	var result struct{ Items []flow.BacklogItem }
	if err := json.Unmarshal(out.Bytes(), &result); code != 0 || err != nil || len(result.Items) != 2 || len(result.Items[0].After) != 1 || result.Items[0].After[0] != "notion:[redacted]-0000-0000-000000000005" || !strings.Contains(notes.String(), "notion:[redacted]-0000-0000-000000000006") {
		t.Fatal(code, out.String(), notes.String(), err)
	}
}

func TestNotionItemsCLICompletenessFailuresHaveNoStdout(t *testing.T) {
	t.Setenv("NOTION_TOKEN", notionToken)
	t.Setenv("METRONOME_ITEMS", "")
	for _, which := range []string{"marker", "last marker", "cursor", "500 rows", "partial", "not page", "trash", "missing status", "wrong status", "missing rank", "wrong rank", "missing labels", "wrong labels", "property error", "property cursor", "property marker"} {
		t.Run(which, func(t *testing.T) {
			row := strings.TrimSuffix(notionRow(notionPage, "ready"), "}}") + `,"Rank":{"id":"rank","type":"number","number":null},"Labels":{"id":"labels","type":"multi_select","multi_select":[]}}}`
			schema := strings.TrimSuffix(notionSchema, "}}") + `,"Rank":{"id":"rank","type":"number"},"Labels":{"id":"labels","type":"multi_select"}}}`
			url := notionServer(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/data_sources/" + notionSource:
					fmt.Fprint(w, schema)
				case "/data_sources/" + notionSource + "/query":
					var body struct {
						Cursor string `json:"start_cursor"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					next := notionList(row)
					switch which {
					case "last marker":
						if body.Cursor == "" {
							next = strings.Replace(next, `"has_more":false,"next_cursor":null`, `"has_more":true,"next_cursor":"next"`, 1)
						} else {
							next = strings.TrimSuffix(notionList(""), "}") + `,"request_status":{"type":"incomplete"}}`
						}
					case "marker":
						next = strings.TrimSuffix(next, "}") + `,"request_status":{"type":"incomplete"}}`
					case "cursor":
						next = strings.Replace(next, `"has_more":false`, `"has_more":true`, 1)
					case "500 rows":
						next = notionList(strings.TrimSuffix(strings.Repeat(row+",", 500), ","))
					case "not page":
						next = strings.Replace(next, `"object":"page"`, `"object":"user"`, 1)
					case "trash":
						next = strings.Replace(next, `"object":"page"`, `"object":"page","in_trash":true`, 1)
					case "partial", "missing status", "wrong status", "missing rank", "wrong rank", "missing labels", "wrong labels":
						var page map[string]any
						if err := json.Unmarshal([]byte(row), &page); err != nil {
							t.Error(err)
							w.WriteHeader(500)
							return
						}
						if which == "partial" {
							delete(page, "created_time")
						} else {
							mode, name, _ := strings.Cut(which, " ")
							props := page["properties"].(map[string]any)
							key := strings.ToUpper(name[:1]) + name[1:]
							if mode == "missing" {
								delete(props, key)
							} else {
								props[key].(map[string]any)["type"] = "rich_text"
							}
						}
						data, _ := json.Marshal(page)
						next = notionList(string(data))
					}
					fmt.Fprint(w, next)
				case "/pages/" + notionPage + "/properties/title":
					switch which {
					case "property error":
						w.WriteHeader(404)
					case "property cursor":
						fmt.Fprint(w, strings.Replace(notionList(""), `"has_more":false`, `"has_more":true`, 1))
					case "property marker":
						fmt.Fprint(w, strings.TrimSuffix(notionList(""), "}")+`,"request_status":{"type":"incomplete"}}`)
					default:
						t.Error("read properties after an incomplete query")
						w.WriteHeader(500)
					}
				default:
					t.Errorf("unexpected request: %s", r.URL)
					w.WriteHeader(404)
				}
			})
			args := []string{"notion", "items", "--database", notionSource, "--ready-statuses", "Ready", "--owner", "pat", "--rank-property", "Rank", "--labels-property", "Labels", "--token-env", "NOTION_TOKEN"}
			var out, notes bytes.Buffer
			if code := cli.RunWithDeps(t.Context(), args, &out, &notes, cli.Deps{NotionBaseURL: url}); code != 1 || out.Len() != 0 || notes.Len() == 0 || strings.Contains(notes.String(), notionToken) {
				t.Fatal(code, out.String(), notes.String())
			}
		})
	}
}

func TestNotionItemsCLIContextRedaction(t *testing.T) {
	t.Setenv("NOTION_TOKEN", notionToken)
	t.Setenv("METRONOME_ITEMS", "")
	const linked = "00000000-0000-0000-0000-000000000020"
	const schema = `{"object":"data_source","properties":{"Name":{"id":"title","type":"title"},"Spec":{"id":"spec_id","type":"relation","relation":{"data_source_id":"00000000-0000-0000-0000-000000000050"}},"Status":{"id":"status_id","type":"status","status":{"options":[{"id":"ready","name":"Ready"},{"id":"done","name":"Done"}]}}}}`
	paragraph := func(text string) string {
		return fmt.Sprintf(`{"object":"block","type":"paragraph","paragraph":{"rich_text":[{"plain_text":%q}]}}`, text)
	}
	for _, tc := range []struct{ name, title, rowBody, linkedBody string }{
		{"title and body", "Spec " + notionToken, "", "Body " + notionToken},
		{"token straddles cut", "Spec", "", strings.Repeat("x", 1490) + notionToken},
		{"total length", "Spec", strings.Repeat("r", 3900), strings.Repeat("b", 1000)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			url := notionServer(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/data_sources/" + notionSource:
					fmt.Fprint(w, schema)
				case "/data_sources/" + notionSource + "/query":
					fmt.Fprint(w, notionList(notionRow(notionPage, "ready")))
				case "/pages/" + notionPage + "/properties/title":
					fmt.Fprint(w, notionList(`{"object":"property_item","type":"title","title":{"plain_text":"Row"}}`))
				case "/blocks/" + notionPage + "/children":
					if tc.rowBody == "" {
						fmt.Fprint(w, notionList(""))
					} else {
						fmt.Fprint(w, notionList(paragraph(tc.rowBody)))
					}
				case "/pages/" + notionPage + "/properties/spec_id":
					fmt.Fprint(w, notionList(fmt.Sprintf(`{"object":"property_item","type":"relation","relation":{"id":%q}}`, linked)))
				case "/pages/" + linked:
					fmt.Fprintf(w, `{"object":"page","id":%q,"created_time":"2026-12-03T00:00:00Z","in_trash":false,"properties":{"Title":{"id":"title","type":"title"}}}`, linked)
				case "/pages/" + linked + "/properties/title":
					fmt.Fprint(w, notionList(fmt.Sprintf(`{"object":"property_item","type":"title","title":{"plain_text":%q}}`, tc.title)))
				case "/blocks/" + linked + "/children":
					fmt.Fprint(w, notionList(paragraph(tc.linkedBody)))
				default:
					t.Errorf("unexpected %s", r.URL)
					w.WriteHeader(404)
				}
			})
			args := []string{"notion", "items", "--database", notionSource, "--ready-statuses", "Ready", "--owner", "pat", "--token-env", "NOTION_TOKEN", "--context-properties", "Spec"}
			var out, notes bytes.Buffer
			code := cli.RunWithDeps(t.Context(), args, &out, &notes, cli.Deps{NotionBaseURL: url})
			var result struct{ Items []flow.BacklogItem }
			if err := json.Unmarshal(out.Bytes(), &result); err != nil || code != 0 || len(result.Items) != 1 {
				t.Fatal(code, out.String(), notes.String(), err)
			}
			details := result.Items[0].Details
			for end := 8; end <= len(notionToken); end++ {
				if strings.Contains(details, notionToken[:end]) {
					t.Fatalf("token prefix %q survived in %q", notionToken[:end], details)
				}
			}
			if strings.Contains(out.String()+notes.String(), notionToken) || utf8.RuneCountInString(details) > 4000 || !strings.Contains(details, "[Spec] ") {
				t.Fatal(out.String(), notes.String())
			}
			if tc.name == "title and body" && details != "[Spec] Spec [redacted]\n\nBody [redacted]" {
				t.Fatalf("%q", details)
			}
		})
	}
	t.Run("empty entry", func(t *testing.T) {
		var out, notes bytes.Buffer
		args := []string{"notion", "items", "--database", notionSource, "--ready-statuses", "Ready", "--owner", "pat", "--token-env", "NOTION_TOKEN", "--context-properties", "A,,B"}
		if code := cli.RunWithDeps(t.Context(), args, &out, &notes, cli.Deps{NotionBaseURL: "http://127.0.0.1:1"}); code != 2 || out.Len() != 0 || !strings.Contains(notes.String(), "--context-properties") {
			t.Fatal(code, out.String(), notes.String())
		}
	})
	t.Run("invalid property", func(t *testing.T) {
		url := notionServer(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/data_sources/"+notionSource {
				t.Errorf("unexpected %s", r.URL)
			}
			fmt.Fprint(w, schema)
		})
		var out, notes bytes.Buffer
		args := []string{"notion", "items", "--database", notionSource, "--ready-statuses", "Ready", "--owner", "pat", "--token-env", "NOTION_TOKEN", "--context-properties", "Name"}
		if code := cli.RunWithDeps(t.Context(), args, &out, &notes, cli.Deps{NotionBaseURL: url}); code != 1 || out.Len() != 0 || !strings.Contains(notes.String(), `"Name"`) {
			t.Fatal(code, out.String(), notes.String())
		}
	})
}
