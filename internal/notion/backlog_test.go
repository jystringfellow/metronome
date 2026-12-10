package notion

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/store"
)

func fixture(t *testing.T, w http.ResponseWriter, name string) {
	t.Helper()
	data, err := os.ReadFile("testdata/2025-09-03/synthetic/" + name + ".json")
	if err != nil {
		t.Error(err)
		w.WriteHeader(500)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(data)
}

func testID(number int) string { return fmt.Sprintf("00000000-0000-0000-0000-%012x", number) }

func queryList(rows ...any) object {
	if rows == nil {
		rows = []any{}
	}
	return object{"object": "list", "results": rows, "has_more": false, "next_cursor": nil}
}

func testOption(id, name string) object { return object{"id": id, "name": name} }

func testRow(id, kind string, live any) object {
	return object{"object": "page", "id": id, "created_time": "2026-12-03T00:00:00Z", "in_trash": false,
		"parent": object{"type": "data_source_id", "data_source_id": testSource}, "properties": object{
			"Status": object{"id": "status_id", "type": kind, kind: live},
			"Rank":   object{"id": "rank_id", "type": "number", "number": nil},
			"Labels": object{"id": "labels_id", "type": "multi_select", "multi_select": []any{}},
		}}
}

func testProperty(kind string, value any) object {
	return object{"object": "property_item", "type": kind, kind: value}
}

func testItems() ItemsOptions {
	return ItemsOptions{Database: testSource, Status: "Status", Title: "Name", Owner: "fallback", Ready: []string{"Ready"}, Done: []string{"Done"}}
}

func paragraph(parts ...string) object {
	return textBlock("paragraph", parts...)
}

func textBlock(kind string, parts ...string) object {
	text := make([]object, 0, len(parts))
	for _, part := range parts {
		text = append(text, object{"plain_text": part})
	}
	return object{"object": "block", "type": kind, kind: object{"rich_text": text}}
}

func todo(text string, checked bool) object {
	block := textBlock("to_do", text)
	block["to_do"].(object)["checked"] = checked
	return block
}

func more(list object, cursor string) object {
	list["has_more"], list["next_cursor"] = true, cursor
	return list
}

func TestItemsBodyIntentAndDetails(t *testing.T) {
	long := strings.Repeat("界", 499)
	intent := github.CapIntent("one\n\n" + long)
	heading := strings.Repeat("界", 4001)
	atCap := strings.Repeat("界", 3497)
	bounded := "one" + strings.Repeat("\n\nh", 199)
	for _, tc := range []struct {
		name, intent, details string
		size, requests        int
	}{
		{"short", "one\n\ntwo", "one\n\ntwo", 100, 1},
		{"rune-capped", intent, "one\n\n" + long + "\n\nlater", 100, 2},
		{"rune-capped at size one", intent, "one\n\n" + long, 1, 2},
		{"heading and bullet ignored for intent", "first paragraph\n\nsecond paragraph", "first paragraph\n\nignored heading\n\n- ignored bullet\n\nsecond paragraph", 100, 2},
		{"formatted", "intro", "Problem\n\nintro\n\nProposal\n\n- step\n\n- [ ] open\n\n- [x] done", 100, 1},
		{"block-bounded", "one…", bounded + "…", 100, 2},
		{"short pages", "one…", bounded + "…", 70, 3},
		{"exactly 200 blocks", "one", bounded, 100, 2},
		{"both bounds met", intent, "one\n\n" + long + "\n\n" + heading, 100, 1},
		{"bullets then intent later", "later intent", strings.Repeat("- bullet\n\n", 100) + "later intent", 100, 2},
		{"details bound before intent", "later intent", heading, 100, 2},
		{"normalized details bound", github.CapIntent(long + "xx"), long + "xx\n\n" + atCap + "\n\nz", 100, 2},
		{"intent property set", "property text", "", 100, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := testItems()
			if tc.requests == 0 {
				options.Intent = "Intent"
			}
			requests := 0
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/data_sources/" + testSource:
					fixture(t, w, "status-schema")
				case "/data_sources/" + testSource + "/query":
					testJSON(w, queryList(testRow(testPage, "status", nil)))
				case "/pages/" + testPage + "/properties/title":
					testJSON(w, queryList())
				case "/pages/" + testPage + "/properties/intent_id":
					testJSON(w, queryList(testProperty("rich_text", object{"plain_text": "property text"})))
				case "/blocks/" + testPage + "/children":
					requests++
					if requests > tc.requests {
						t.Errorf("unnecessary block request: %s", r.URL)
						w.WriteHeader(500)
						return
					}
					cursor := ""
					if requests > 1 {
						cursor = strconv.Itoa(requests - 1)
						if tc.name == "heading and bullet ignored for intent" {
							cursor = "blocks-next"
						}
					}
					if r.Method != "GET" || r.URL.Query().Get("page_size") != strconv.Itoa(tc.size) || r.URL.Query().Get("start_cursor") != cursor {
						t.Errorf("unexpected block request: %s %s", r.Method, r.URL)
					}
					switch tc.name {
					case "short":
						testJSON(w, queryList(paragraph("o", "ne"), paragraph(), paragraph("two")))
					case "rune-capped":
						if requests == 1 {
							testJSON(w, more(queryList(paragraph("one"), paragraph(long)), "1"))
						} else {
							testJSON(w, queryList(paragraph("later")))
						}
					case "rune-capped at size one":
						if requests == 1 {
							testJSON(w, more(queryList(paragraph("one")), "1"))
						} else {
							testJSON(w, queryList(paragraph(long)))
						}
					case "heading and bullet ignored for intent":
						if requests == 1 {
							fixture(t, w, "blocks-first")
						} else {
							fixture(t, w, "blocks-last")
						}
					case "formatted":
						testJSON(w, queryList(textBlock("heading_2", "Problem"), paragraph("intro"), textBlock("heading_3", "Proposal"),
							textBlock("numbered_list_item", "ste", "p"), todo("open", false), todo("done", true), textBlock("bulleted_list_item", "\x1b \t"),
							object{"object": "block", "type": "divider"}))
					case "both bounds met":
						testJSON(w, more(queryList(paragraph("one"), paragraph(long), paragraph(heading), paragraph("unused")), "1"))
					case "bullets then intent later":
						if requests == 1 {
							blocks := make([]any, tc.size)
							for index := range blocks {
								blocks[index] = textBlock("bulleted_list_item", "bullet")
							}
							testJSON(w, more(queryList(blocks...), "1"))
						} else {
							testJSON(w, queryList(paragraph("later intent")))
						}
					case "details bound before intent":
						if requests == 1 {
							testJSON(w, more(queryList(textBlock("heading_1", heading)), "1"))
						} else {
							testJSON(w, queryList(paragraph("later intent")))
						}
					case "normalized details bound":
						if requests == 1 {
							testJSON(w, more(queryList(paragraph(long+"xx"), textBlock("heading_1", atCap+strings.Repeat("\x1b", 20))), "1"))
						} else {
							testJSON(w, more(queryList(textBlock("heading_2", "z"), paragraph("unused")), "2"))
						}
					default:
						blocks := make([]any, tc.size)
						for index := range blocks {
							blocks[index] = textBlock("heading_2", "h")
						}
						if requests == 1 {
							blocks[0] = paragraph("one")
						}
						response := queryList(blocks...)
						if tc.name != "exactly 200 blocks" || requests == 1 {
							more(response, strconv.Itoa(requests))
						}
						testJSON(w, response)
					}
				default:
					t.Errorf("unexpected path: %s", r.URL)
					w.WriteHeader(404)
				}
			})
			client.pageSize = tc.size
			items, err := client.Items(t.Context(), options, io.Discard)
			if err != nil || len(items) != 1 || items[0].Intent != tc.intent || items[0].Details != tc.details || requests != tc.requests {
				t.Fatalf("items = %+v, requests = %d, error = %v", items, requests, err)
			}
			if tc.name == "both bounds met" && !strings.HasSuffix(github.CapDetails(items[0].Details), "…") {
				t.Fatal("expected details ellipsis only after capping")
			}
			t.Logf("%d block requests at page size %d", requests, tc.size)
		})
	}
}

func TestItemsRejectsInvalidBodyBlocks(t *testing.T) {
	for _, kind := range []string{"paragraph", "heading_1", "heading_2", "heading_3", "bulleted_list_item", "numbered_list_item", "to_do"} {
		for _, tc := range []struct {
			name string
			data object
			want string
		}{
			{"missing payload", nil, "block"},
			{"null rich text", object{"rich_text": nil, "checked": false}, "block"},
			{"missing plain text", object{"rich_text": []object{{}}, "checked": false}, "text item"},
			{"missing checked", object{"rich_text": []object{{"plain_text": "task"}}}, "block"},
		} {
			if tc.name == "missing checked" && kind != "to_do" {
				continue
			}
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/data_sources/" + testSource:
						fixture(t, w, "status-schema")
					case "/data_sources/" + testSource + "/query":
						testJSON(w, queryList(testRow(testPage, "status", nil)))
					case "/pages/" + testPage + "/properties/title":
						testJSON(w, queryList())
					case "/blocks/" + testPage + "/children":
						block := object{"object": "block", "type": kind}
						if tc.data != nil {
							block[kind] = tc.data
						}
						testJSON(w, queryList(paragraph(strings.Repeat("x", 501)), block))
					default:
						t.Errorf("unexpected path: %s", r.URL)
						w.WriteHeader(404)
					}
				})
				items, err := client.Items(t.Context(), testItems(), io.Discard)
				if err == nil || !strings.Contains(err.Error(), "invalid Notion "+kind+" "+tc.want) || len(items) != 0 {
					t.Fatal(items, err)
				}
			})
		}
	}
}

func TestItemsPageSize(t *testing.T) {
	var queryCalls, titleCalls, blockCalls, relationCalls int
	checkCursor := func(endpoint string, calls int, size, cursor string) {
		t.Helper()
		want := ""
		if calls == 2 {
			want = endpoint + "-next"
		}
		if calls > 2 || size != "1" || cursor != want {
			t.Errorf("%s request %d: size %q, cursor %q (want %q)", endpoint, calls, size, cursor, want)
		}
	}
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		size, cursor := r.URL.Query().Get("page_size"), r.URL.Query().Get("start_cursor")
		response := queryList()
		switch r.URL.Path {
		case "/data_sources/" + testSource:
			fixture(t, w, "relation-schema")
			return
		case "/data_sources/" + testSource + "/query":
			queryCalls++
			var body struct {
				Size   int    `json:"page_size"`
				Cursor string `json:"start_cursor"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			checkCursor("query", queryCalls, strconv.Itoa(body.Size), body.Cursor)
			response = queryList(testRow(testID(queryCalls+1), "select", nil))
			if queryCalls == 1 {
				more(response, "query-next")
			}
		case "/pages/" + testPage + "/properties/title":
			titleCalls++
			checkCursor("title", titleCalls, size, cursor)
			response = queryList(testProperty("title", object{"plain_text": strconv.Itoa(titleCalls)}))
			if titleCalls == 1 {
				more(response, "title-next")
			}
		case "/blocks/" + testPage + "/children":
			blockCalls++
			checkCursor("blocks", blockCalls, size, cursor)
			response = queryList(paragraph(strconv.Itoa(blockCalls)))
			if blockCalls == 1 {
				more(response, "blocks-next")
			}
		case "/pages/" + testPage + "/properties/after_id":
			relationCalls++
			checkCursor("relation", relationCalls, size, cursor)
			if relationCalls == 1 {
				fixture(t, w, "relation-first")
			} else {
				fixture(t, w, "relation-last")
			}
			return
		case "/pages/" + testID(3) + "/properties/title", "/pages/" + testID(3) + "/properties/after_id", "/blocks/" + testID(3) + "/children":
			if size != "1" || cursor != "" {
				t.Errorf("unexpected second row request: %s", r.URL)
			}
		default:
			t.Errorf("unexpected path: %s", r.URL)
			w.WriteHeader(404)
			return
		}
		testJSON(w, response)
	})
	client.pageSize = 1
	options := testItems()
	options.After = "Blocked by"
	var notes bytes.Buffer
	items, err := client.Items(t.Context(), options, &notes)
	wantNote := "notion:" + testPage + " waits on notion:" + testID(5) + ", which is outside the query result\n"
	if err != nil || len(items) != 2 || items[0].Title != "12" || items[0].Intent != "1\n\n2" || items[0].Details != "1\n\n2" || !reflect.DeepEqual(items[0].After, []string{"notion:" + testID(3)}) || notes.String() != wantNote {
		t.Fatal(items, notes.String(), err)
	}
	if queryCalls != 2 || titleCalls != 2 || blockCalls != 2 || relationCalls != 2 {
		t.Fatal(queryCalls, titleCalls, blockCalls, relationCalls)
	}
}

func TestItemsAfterRelation(t *testing.T) {
	for _, invalid := range []bool{false, true} {
		t.Run(fmt.Sprintf("invalid=%t", invalid), func(t *testing.T) {
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/data_sources/" + testSource:
					fixture(t, w, "relation-schema")
				case "/data_sources/" + testSource + "/query":
					data, _ := io.ReadAll(r.Body)
					if strings.Contains(string(data), `"Done"`) || !strings.Contains(string(data), `"filter"`) {
						t.Errorf("expected Done to be excluded: %s", data)
					}
					testJSON(w, queryList(testRow(testPage, "select", nil), testRow(testID(3), "select", nil), testRow(testID(4), "select", nil)))
				case "/pages/" + testPage + "/properties/after_id":
					relation := func(id string) object { return testProperty("relation", object{"id": id}) }
					if r.URL.Query().Get("start_cursor") == "next" {
						last := testID(3)
						if invalid {
							last = "invalid"
						}
						testJSON(w, queryList(relation(testID(4)), relation(testPage), relation(last), relation(testID(5))))
					} else {
						testJSON(w, more(queryList(relation(strings.ReplaceAll(testID(4), "-", "")), relation(testID(5))), "next"))
					}
				default:
					testJSON(w, queryList())
				}
			})
			options := testItems()
			options.After = "Blocked by"
			var notes bytes.Buffer
			items, err := client.Items(t.Context(), options, &notes)
			if invalid {
				if err == nil || !strings.Contains(err.Error(), "invalid Notion relation item") || items != nil {
					t.Fatal(items, err)
				}
				return
			}
			want := []string{"notion:" + testID(4), "notion:" + testID(3)}
			wantNote := "notion:" + testPage + " waits on notion:" + testID(5) + ", which is outside the query result\n"
			if err != nil || len(items) != 3 || !reflect.DeepEqual(items[0].After, want) || notes.String() != wantNote {
				t.Fatal(items, notes.String(), err)
			}
		})
	}
}

func TestItemsExactQueryAndPropertyPagination(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/pages/") && r.URL.Query().Get("page_size") != "100" {
			t.Errorf("expected default property page size: %s", r.URL)
		}
		switch r.URL.Path {
		case "/data_sources/" + testSource:
			fixture(t, w, "status-schema")
		case "/data_sources/" + testSource + "/query":
			data, _ := io.ReadAll(r.Body)
			const want = `{"page_size":100,"sorts":[{"direction":"ascending","timestamp":"created_time"}],"filter":{"or":[{"property":"status_id","status":{"equals":"Ready"}},{"property":"status_id","status":{"equals":"In progress"}},{"property":"status_id","status":{"is_empty":true}}]}}`
			if r.Method != "POST" || string(data) != want || r.URL.RawQuery != "filter_properties=status_id&filter_properties=rank_id&filter_properties=labels_id" {
				t.Errorf("unexpected query: %s %s %s", r.Method, r.URL, data)
			}
			fixture(t, w, "query-null")
		case "/pages/" + testPage + "/properties/title":
			if r.URL.Query().Get("start_cursor") == "title-next" {
				fixture(t, w, "title-last")
			} else {
				fixture(t, w, "title-first")
			}
		case "/pages/" + testPage + "/properties/intent_id":
			if r.URL.Query().Get("start_cursor") == "text-next" {
				fixture(t, w, "text-last")
			} else {
				fixture(t, w, "text-first")
			}
		case "/pages/" + testPage + "/properties/people_id":
			if r.URL.Query().Get("start_cursor") == "people-next" {
				fixture(t, w, "people-last")
			} else {
				fixture(t, w, "people-first")
			}
		case "/users/" + testUser:
			fixture(t, w, "user")
		default:
			t.Errorf("unexpected path: %s", r.URL)
			w.WriteHeader(404)
		}
	})
	options := testItems()
	options.Intent, options.People, options.Rank, options.Labels = "Intent", "People", "Rank", "Labels"
	items, err := client.Items(t.Context(), options, io.Discard)
	if err != nil || len(items) != 1 {
		t.Fatal(items, err)
	}
	got := items[0]
	if got.Title != "A title across pages" || got.Intent != "Line one\nLine two" || got.Ref != "notion:"+testPage || got.Owner != "person@example.com" || got.ClaimedBy != "status unset" || got.OwnerDefaulted {
		t.Fatal(got)
	}
}

func TestItemsQueryEscapedPropertyIDs(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /data_sources/" + testSource:
			testJSON(w, object{"object": "data_source", "id": testSource, "properties": object{
				"Status": object{"id": "%3AabC", "type": "status", "status": object{"options": []object{testOption("ready", "Ready"), testOption("done", "Done")}}},
				"Name":   object{"id": "title", "type": "title"},
				"Rank":   object{"id": "a%3Fb", "type": "number"},
				"Labels": object{"id": "l%2Fc", "type": "multi_select"},
			}})
		case "POST /data_sources/" + testSource + "/query":
			const wantQuery = "filter_properties=%3AabC&filter_properties=a%3Fb&filter_properties=l%2Fc"
			if r.URL.RawQuery != wantQuery {
				t.Errorf("raw query = %q, want %q", r.URL.RawQuery, wantQuery)
			}
			const wantBody = `{"page_size":100,"sorts":[{"direction":"ascending","timestamp":"created_time"}],"filter":{"or":[{"property":"%3AabC","status":{"equals":"Ready"}},{"property":"%3AabC","status":{"is_empty":true}}]}}`
			data, err := io.ReadAll(r.Body)
			if err != nil || string(data) != wantBody {
				t.Errorf("query body = %s, want %s (read error: %v)", data, wantBody, err)
			}
			testJSON(w, queryList())
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	options := testItems()
	options.Rank, options.Labels = "Rank", "Labels"
	if items, err := client.Items(t.Context(), options, io.Discard); err != nil || len(items) != 0 {
		t.Fatal(items, err)
	}
}

func TestItemsRejectsInvalidSchemaBeforeQuery(t *testing.T) {
	for _, name := range []string{"missing property", "wrong property", "ready unknown", "done unknown", "overlap", "100 open", "after missing", "after wrong type", "after other source", "after no source"} {
		t.Run(name, func(t *testing.T) {
			options := testItems()
			properties := object{"Name": object{"id": "title", "type": "title"}}
			choices := []any{testOption("ready", "Ready"), testOption("done", "Done")}
			switch name {
			case "missing property":
				options.Rank = "Rank"
			case "wrong property":
				options.Rank = "Name"
			case "after missing":
				options.After = "Blocked by"
			case "after wrong type":
				options.After = "Blocked by"
				properties[options.After] = object{"id": "after_id", "type": "rich_text"}
			case "after other source", "after no source":
				options.After = "Blocked by"
				relation := object{"database_id": testSource}
				if name == "after other source" {
					relation["data_source_id"] = testID(99)
				}
				properties[options.After] = object{"id": "after_id", "type": "relation", "relation": relation}
			case "ready unknown":
				options.Ready = []string{"Unknown"}
			case "done unknown":
				options.Done = []string{"Unknown"}
			case "overlap":
				options.Done = []string{"Ready"}
			case "100 open":
				for index := 0; index < 99; index++ {
					choices = append(choices, testOption(fmt.Sprint(index), fmt.Sprint(index)))
				}
			}
			properties["Status"] = object{"id": "status_id", "type": "select", "select": object{"options": choices}}
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.URL.Path != "/data_sources/"+testSource {
					t.Errorf("queried invalid schema: %s", r.URL)
				}
				testJSON(w, object{"object": "data_source", "properties": properties})
			})
			if items, err := client.Items(t.Context(), options, io.Discard); err == nil || items != nil {
				t.Fatal(items, err)
			}
		})
	}
}

func TestItemsIncompleteQuery(t *testing.T) {
	for _, name := range []string{"incomplete first", "incomplete last", "null marker", "broken cursor", "partial page", "non page", "trashed", "missing status", "wrong status", "missing rank", "wrong rank", "missing labels", "wrong labels"} {
		t.Run(name, func(t *testing.T) {
			options := testItems()
			options.Rank, options.Labels = "Rank", "Labels"
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/data_sources/" + testSource:
					fixture(t, w, "status-schema")
					return
				case "/data_sources/" + testSource + "/query":
				default:
					t.Errorf("read property despite incomplete query: %s", r.URL)
					w.WriteHeader(500)
					return
				}
				row := testRow(testPage, "status", nil)
				result := queryList(row)
				switch name {
				case "incomplete first":
					fixture(t, w, "incomplete")
					return
				case "incomplete last":
					data, _ := io.ReadAll(r.Body)
					if bytes.Contains(data, []byte(`"start_cursor":"next"`)) {
						result["request_status"] = object{"type": "incomplete"}
					} else {
						result["has_more"], result["next_cursor"] = true, "next"
					}
				case "null marker":
					result["request_status"] = nil
				case "broken cursor":
					result["has_more"] = true
				case "partial page":
					delete(row, "created_time")
				case "non page":
					row["object"] = "data_source"
				case "trashed":
					row["in_trash"] = true
				default:
					action, field, _ := strings.Cut(name, " ")
					key := strings.ToUpper(field[:1]) + field[1:]
					props := row["properties"].(object)
					if action == "missing" {
						delete(props, key)
					} else {
						props[key].(object)["type"] = "rich_text"
					}
				}
				testJSON(w, result)
			})
			if items, err := client.Items(t.Context(), options, io.Discard); err == nil || items != nil {
				t.Fatal(items, err)
			}
		})
	}
}

func TestItemsPinnedCompletenessCutoff(t *testing.T) {
	for _, count := range []int{499, 500} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			var rows []any
			for index := range count {
				rows = append(rows, testRow(testID(index+10), "status", testOption("ready", "Ready")))
			}
			reads := 0
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/data_sources/" + testSource:
					fixture(t, w, "status-schema")
				case "/data_sources/" + testSource + "/query":
					testJSON(w, queryList(rows...))
				default:
					reads++
					testJSON(w, queryList())
				}
			})
			items, err := client.Items(t.Context(), testItems(), io.Discard)
			if count == 500 {
				if err == nil || items != nil || reads != 0 {
					t.Fatal(len(items), err, reads)
				}
			} else if err != nil || len(items) != count || reads != 2*count || items[0].Title != "Untitled" {
				t.Fatal(len(items), err, reads)
			}
		})
	}
}

func TestItemsPropertyReadFailuresAndPeopleFallback(t *testing.T) {
	for _, name := range []string{"HTTP error", "broken cursor", "incomplete", "empty with fallback", "empty without fallback", "person missing email"} {
		t.Run(name, func(t *testing.T) {
			options := testItems()
			options.People = "People"
			if name == "empty without fallback" {
				options.Owner = ""
			}
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/data_sources/" + testSource:
					fixture(t, w, "status-schema")
				case "/data_sources/" + testSource + "/query":
					testJSON(w, queryList(testRow(testPage, "status", nil)))
				case "/pages/" + testPage + "/properties/title":
					testJSON(w, queryList())
				case "/blocks/" + testPage + "/children":
					testJSON(w, queryList())
				case "/pages/" + testPage + "/properties/people_id":
					switch name {
					case "HTTP error":
						w.WriteHeader(403)
					case "broken cursor":
						list := queryList()
						list["has_more"] = true
						testJSON(w, list)
					case "incomplete":
						fixture(t, w, "incomplete")
					case "person missing email":
						testJSON(w, queryList(testProperty("people", object{"object": "user", "type": "person", "person": object{}})))
					default:
						fixture(t, w, "people-empty")
					}
				default:
					t.Errorf("unexpected request: %s", r.URL)
					w.WriteHeader(404)
				}
			})
			items, err := client.Items(t.Context(), options, io.Discard)
			if name == "empty with fallback" {
				if err != nil || len(items) != 1 || !items[0].OwnerDefaulted || items[0].Owner != "fallback" {
					t.Fatal(items, err)
				}
			} else if err == nil || items != nil || (name == "person missing email" && !strings.Contains(err.Error(), "including email addresses capability")) {
				t.Fatal(items, err)
			}
		})
	}
}

func TestItemsOrderMappingAndLimits(t *testing.T) {
	rows := []any{testRow(testID(10), "status", nil), testRow(testID(11), "status", testOption("ready", "Ready")), testRow(testID(12), "status", testOption("progress", "In progress")), testRow(testID(13), "status", testOption("progress", "In progress"))}
	var labels []any
	for _, name := range []string{"tier:2", "!!!", "Tag", "tag"} {
		labels = append(labels, testOption("label", name))
	}
	for index := range 21 {
		labels = append(labels, testOption("label", fmt.Sprintf("tag-%d", index)))
	}
	props := rows[1].(object)["properties"].(object)
	props["Labels"].(object)["multi_select"] = labels
	props["Rank"].(object)["number"] = 1
	rows[3].(object)["created_time"] = "2026-12-02T00:00:00Z"
	options := testItems()
	options.Rank, options.Labels, options.Criteria = "Rank", "Labels", "Criteria"
	options.Local = map[string]flow.ItemStatus{"notion:" + testID(12): flow.ItemExecuting}
	criteria := strings.Repeat("criterion\n", 50)
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/data_sources/"+testSource:
			fixture(t, w, "status-schema")
		case r.Method == "POST":
			testJSON(w, queryList(rows...))
		case strings.HasSuffix(r.URL.Path, "/criteria_id"):
			testJSON(w, queryList(testProperty("rich_text", object{"plain_text": criteria})))
		default:
			testJSON(w, queryList())
		}
	})
	var notes bytes.Buffer
	items, err := client.Items(t.Context(), options, &notes)
	if err != nil || len(items) != 4 {
		t.Fatal(items, err)
	}
	for index, want := range []int{11, 13, 10, 12} {
		if items[index].Ref != "notion:"+testID(want) {
			t.Fatal(items)
		}
	}
	if items[0].ClaimedBy != "" || items[1].ClaimedBy != "status In progress" || items[2].ClaimedBy != "status unset" || items[3].ClaimedBy != "" ||
		items[0].PredictedTier == nil || *items[0].PredictedTier != 2 || len(items[0].Labels) != 20 || items[0].Labels[0] != "tag" || items[0].Labels[1] != "tag-0" || !strings.Contains(notes.String(), "label") || len(items[0].Criteria) != 50 {
		t.Fatal(items, notes.String())
	}
	rows[0], rows[3] = rows[3], rows[0]
	if shuffled, err := client.Items(t.Context(), options, io.Discard); err != nil || !reflect.DeepEqual(items, shuffled) {
		t.Fatal(shuffled, err)
	}
	criteria += "one too many"
	if items, err := client.Items(t.Context(), options, io.Discard); err == nil || items != nil {
		t.Fatal(items, err)
	}
	criteria = ""
	props["Labels"].(object)["multi_select"] = append(labels, testOption("conflict", "tier:3"))
	if items, err := client.Items(t.Context(), options, io.Discard); err == nil || items != nil {
		t.Fatal(items, err)
	}
}

func TestItemsEmailOwners(t *testing.T) {
	for _, tc := range []struct {
		name, email, want        string
		partial, noPeople, empty bool
	}{
		{name: "full", email: " Pat.Lee@EXAMPLE.COM ", want: "pat.lee@example.com"},
		{name: "partial", email: " Pat.Lee@EXAMPLE.COM ", want: "pat.lee@example.com", partial: true},
		{name: "non-email", email: "TEAM\\Pat", want: "TEAM\\Pat"},
		{name: "ascii-only", email: "Pat.K@EXAMPLE.COM", want: "pat.K@example.com"},
		{name: "empty people", want: "Fallback@EXAMPLE.COM", empty: true},
		{name: "no people property", want: "Fallback@EXAMPLE.COM", noPeople: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := testItems()
			options.People, options.Owner = "People", "Fallback@EXAMPLE.COM"
			if tc.noPeople {
				options.People = ""
			}
			lookups := 0
			person := object{"object": "user", "type": "person", "person": object{"email": tc.email}}
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/data_sources/" + testSource:
					fixture(t, w, "status-schema")
				case "/data_sources/" + testSource + "/query":
					testJSON(w, queryList(testRow(testPage, "status", testOption("ready", "Ready"))))
				case "/pages/" + testPage + "/properties/title":
					testJSON(w, queryList(testProperty("title", object{"plain_text": "Export"})))
				case "/pages/" + testPage + "/properties/people_id":
					if tc.empty {
						testJSON(w, queryList())
						return
					}
					value := person
					if tc.partial {
						value = object{"object": "user", "id": testID(9)}
					}
					testJSON(w, queryList(testProperty("people", value)))
				case "/users/" + testID(9):
					lookups++
					testJSON(w, person)
				case "/blocks/" + testPage + "/children":
					testJSON(w, queryList())
				default:
					t.Errorf("unexpected request: %s", r.URL)
					w.WriteHeader(404)
				}
			})
			items, err := client.Items(t.Context(), options, io.Discard)
			if err != nil || len(items) != 1 || items[0].Owner != tc.want || items[0].OwnerDefaulted != (tc.empty || tc.noPeople) {
				t.Fatal(items, err)
			}
			if tc.partial && lookups != 1 {
				t.Fatal("missing partial-user lookup")
			}
			if tc.name != "full" {
				return
			}
			cfg := flow.DefaultConfig()
			cfg.IntakeActors = []string{"intake"}
			eng, err := flow.NewEngine(t.Context(), cfg, store.NewMemory(), nil)
			if err != nil {
				t.Fatal(err)
			}
			seed := items[0]
			seed.Owner = "Pat.Lee@EXAMPLE.COM"
			if _, err := eng.IntakeSource(t.Context(), "intake", "", "default", "", []flow.BacklogItem{seed}); err != nil {
				t.Fatal(err)
			}
			eng.View(func(s *flow.State) {
				it := s.ItemView("I1")
				if it.Owner != seed.Owner || it.SourceOwner != seed.Owner || it.Status != flow.ItemReady {
					t.Fatal(it)
				}
			})
			if _, err := eng.RaiseFlag(t.Context(), "planner", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Which format?", ""); err != nil {
				t.Fatal(err)
			}
			if _, err := eng.IntakeSource(t.Context(), "intake", "", "default", "", items); err != nil {
				t.Fatal(err)
			}
			eng.View(func(s *flow.State) {
				it := s.ItemView("I1")
				if it.ID != "I1" || it.Owner != tc.want || it.SourceOwner != tc.want || it.PreviousOwner != seed.Owner || it.Status != flow.ItemReady || len(s.Inbox(tc.want)) != 1 || len(s.Inbox(seed.Owner)) != 0 {
					t.Fatal(it)
				}
			})
		})
	}
}

type contextPage struct {
	status, titleStatus, bodyStatus int
	trash                           bool
	title                           string
	body                            []any
}

type contextFixture struct {
	relations map[string]object
	links     map[string][]string
	rowBody   []any
	pages     map[string]contextPage
	requests  []string
}

func (f *contextFixture) client(t *testing.T) Client {
	t.Helper()
	properties := object{
		"Status": object{"id": "status_id", "type": "select", "select": object{"options": []any{testOption("ready", "Ready"), testOption("done", "Done")}}},
		"Name":   object{"id": "title", "type": "title"},
	}
	for name, prop := range f.relations {
		properties[name] = prop
	}
	return testClient(t, func(w http.ResponseWriter, r *http.Request) {
		f.requests = append(f.requests, r.Method+" "+r.URL.Path)
		path := r.URL.Path
		switch {
		case path == "/data_sources/"+testSource:
			testJSON(w, object{"object": "data_source", "properties": properties})
		case path == "/data_sources/"+testSource+"/query":
			testJSON(w, queryList(testRow(testPage, "select", nil)))
		case path == "/pages/"+testPage+"/properties/title":
			testJSON(w, queryList(testProperty("title", object{"plain_text": "Row"})))
		case path == "/blocks/"+testPage+"/children":
			testJSON(w, queryList(f.rowBody...))
		case strings.HasPrefix(path, "/pages/"+testPage+"/properties/"):
			var values []any
			for _, id := range f.links[strings.TrimPrefix(path, "/pages/"+testPage+"/properties/")] {
				values = append(values, testProperty("relation", object{"id": id}))
			}
			testJSON(w, queryList(values...))
		default:
			parts := strings.Split(strings.Trim(path, "/"), "/")
			linked, ok := f.pages[parts[1]]
			if !ok {
				t.Errorf("unexpected path: %s", r.URL)
				w.WriteHeader(500)
				return
			}
			status := linked.status
			if len(parts) == 4 {
				status = linked.titleStatus
			} else if parts[0] == "blocks" {
				status = linked.bodyStatus
			}
			if status != 0 {
				w.WriteHeader(status)
				return
			}
			switch {
			case len(parts) == 2:
				testJSON(w, object{"object": "page", "id": parts[1], "created_time": "2026-12-03T00:00:00Z", "in_trash": linked.trash,
					"parent":     object{"type": "data_source_id", "data_source_id": testID(50)},
					"properties": object{"Title": object{"id": "title", "type": "title"}, "Note": object{"id": "note_id", "type": "rich_text"}}})
			case len(parts) == 4:
				testJSON(w, queryList(testProperty("title", object{"plain_text": linked.title})))
			default:
				testJSON(w, queryList(linked.body...))
			}
		}
	})
}

func (f *contextFixture) requested(prefix string) int {
	count := 0
	for _, request := range f.requests {
		if strings.HasPrefix(request, prefix) {
			count++
		}
	}
	return count
}

func relationSchema(source string) object {
	return object{"id": strings.ToLower(source) + "_id", "type": "relation", "relation": object{"data_source_id": testID(50)}}
}

func contextOptions(names ...string) ItemsOptions {
	options := testItems()
	options.Context = names
	return options
}

func TestItemsContextRelation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		rowBody []any
		want    string
	}{
		{"empty row body", nil, "[Spec] Example spec\n\nLinked detail"},
		{"row details first", []any{paragraph("Row detail")}, "Row detail\n\n[Spec] Example spec\n\nLinked detail"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := &contextFixture{
				relations: map[string]object{"Spec": relationSchema("Spec")},
				links:     map[string][]string{"spec_id": {testID(20)}},
				rowBody:   tc.rowBody,
				pages:     map[string]contextPage{testID(20): {title: "Example spec", body: []any{paragraph("Linked detail")}}},
			}
			var notes bytes.Buffer
			items, err := fixture.client(t).Items(t.Context(), contextOptions("Spec"), &notes)
			if err != nil || len(items) != 1 || items[0].Details != tc.want || items[0].Title != "Row" || notes.Len() != 0 {
				t.Fatalf("%#v %q %v", items, notes.String(), err)
			}
		})
	}
	t.Run("labels, order and duplicates", func(t *testing.T) {
		fixture := &contextFixture{
			relations: map[string]object{"Spec": relationSchema("Spec"), "Docs": relationSchema("Docs")},
			links:     map[string][]string{"spec_id": {testID(20), testPage, testID(20)}, "docs_id": {testID(21), testID(20)}},
			pages: map[string]contextPage{
				testID(20): {title: "Example\nspec", body: []any{paragraph("Linked detail")}},
				testID(21): {title: " ", body: nil},
			},
		}
		var notes bytes.Buffer
		items, err := fixture.client(t).Items(t.Context(), contextOptions("Spec", "Docs"), &notes)
		want := "[Spec] Example spec\n\nLinked detail\n\n[Docs] Untitled"
		if err != nil || len(items) != 1 || items[0].Details != want || notes.Len() != 0 {
			t.Fatalf("%#v %q %v", items, notes.String(), err)
		}
		if fixture.requested("GET /pages/"+testID(20)) != 2 || fixture.requested("GET /pages/"+testPage+"/properties/title") != 1 {
			t.Fatal(fixture.requests)
		}
	})
	t.Run("invalid relation item", func(t *testing.T) {
		fixture := &contextFixture{relations: map[string]object{"Spec": relationSchema("Spec")}, links: map[string][]string{"spec_id": {"invalid"}}}
		if items, err := fixture.client(t).Items(t.Context(), contextOptions("Spec"), io.Discard); err == nil || !strings.Contains(err.Error(), "invalid Notion relation item") || items != nil {
			t.Fatal(items, err)
		}
	})
}

func TestItemsContextUnreadable(t *testing.T) {
	fixture := &contextFixture{
		relations: map[string]object{"Spec": relationSchema("Spec")},
		links:     map[string][]string{"spec_id": {testID(20), testID(21), testID(22), testID(23), testID(24)}},
		pages: map[string]contextPage{
			testID(20): {status: 404},
			testID(21): {status: 403},
			testID(22): {trash: true, title: "Trashed"},
			testID(23): {title: "Readable", body: []any{paragraph("Kept")}},
			testID(24): {bodyStatus: 404, title: "No body access"},
		},
	}
	var notes bytes.Buffer
	items, err := fixture.client(t).Items(t.Context(), contextOptions("Spec"), &notes)
	wantNotes := "notion:" + testPage + " context notion:" + testID(20) + " via \"Spec\" skipped: HTTP 404\n" +
		"notion:" + testPage + " context notion:" + testID(21) + " via \"Spec\" skipped: HTTP 403\n" +
		"notion:" + testPage + " context notion:" + testID(22) + " via \"Spec\" skipped: in trash\n" +
		"notion:" + testPage + " context notion:" + testID(24) + " via \"Spec\" skipped: HTTP 404\n"
	if err != nil || len(items) != 1 || items[0].Details != "[Spec] Readable\n\nKept" || notes.String() != wantNotes {
		t.Fatalf("%#v %q %v", items, notes.String(), err)
	}
	for _, status := range []int{400, 500} {
		t.Run(fmt.Sprintf("HTTP %d fails", status), func(t *testing.T) {
			fixture := &contextFixture{
				relations: map[string]object{"Spec": relationSchema("Spec")},
				links:     map[string][]string{"spec_id": {testID(20)}},
				pages:     map[string]contextPage{testID(20): {titleStatus: status}},
			}
			if items, err := fixture.client(t).Items(t.Context(), contextOptions("Spec"), io.Discard); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("HTTP %d", status)) || items != nil {
				t.Fatal(items, err)
			}
		})
	}
}

func TestItemsContextCaps(t *testing.T) {
	t.Run("pages", func(t *testing.T) {
		fixture := &contextFixture{relations: map[string]object{"Spec": relationSchema("Spec"), "Docs": relationSchema("Docs")}, pages: map[string]contextPage{}}
		fixture.links = map[string][]string{"spec_id": {testID(20), testID(21), testID(22)}, "docs_id": {testID(23), testID(24), testID(25), testID(26)}}
		for number := 20; number <= 26; number++ {
			fixture.pages[testID(number)] = contextPage{title: strconv.Itoa(number), body: []any{paragraph("short")}}
		}
		fixture.pages[testID(21)] = contextPage{status: 404}
		var notes bytes.Buffer
		items, err := fixture.client(t).Items(t.Context(), contextOptions("Spec", "Docs"), &notes)
		wantNotes := "notion:" + testPage + " context notion:" + testID(21) + " via \"Spec\" skipped: HTTP 404\n" +
			"notion:" + testPage + " context: 2 linked pages not read; limit is 5 pages\n"
		want := "[Spec] 20\n\nshort\n\n[Spec] 22\n\nshort\n\n[Docs] 23\n\nshort\n\n[Docs] 24\n\nshort"
		if err != nil || len(items) != 1 || items[0].Details != want || notes.String() != wantNotes {
			t.Fatalf("%#v %q %v", items, notes.String(), err)
		}
		for number := 20; number <= 26; number++ {
			if requested := fixture.requested("GET /pages/" + testID(number)); (number < 25) != (requested > 0) {
				t.Fatal(number, fixture.requests)
			}
		}
	})
	t.Run("body", func(t *testing.T) {
		fixture := &contextFixture{
			relations: map[string]object{"Spec": relationSchema("Spec")},
			links:     map[string][]string{"spec_id": {testID(20)}},
			pages:     map[string]contextPage{testID(20): {title: "Long", body: []any{paragraph(strings.Repeat("word ", 600))}}},
		}
		items, err := fixture.client(t).Items(t.Context(), contextOptions("Spec"), io.Discard)
		if err != nil || len(items) != 1 {
			t.Fatal(items, err)
		}
		body, ok := strings.CutPrefix(items[0].Details, "[Spec] Long\n\n")
		if !ok || !strings.HasSuffix(body, "word…") || utf8.RuneCountInString(body) > 1500 || utf8.RuneCountInString(body) < 1490 {
			t.Fatalf("%q", items[0].Details)
		}
	})
	t.Run("length", func(t *testing.T) {
		fixture := &contextFixture{
			relations: map[string]object{"Spec": relationSchema("Spec")},
			links:     map[string][]string{"spec_id": {testID(20), testID(21), testID(22)}},
			rowBody:   []any{paragraph(strings.Repeat("r", 3900))},
			pages:     map[string]contextPage{},
		}
		for number := 20; number <= 22; number++ {
			fixture.pages[testID(number)] = contextPage{title: "Page", body: []any{paragraph(strings.Repeat("b", 1000))}}
		}
		var notes bytes.Buffer
		items, err := fixture.client(t).Items(t.Context(), contextOptions("Spec"), &notes)
		want := strings.Repeat("r", 3900) + "\n\n[Spec] Page\n\n" + strings.Repeat("b", 1000)
		wantNotes := "notion:" + testPage + " context: 2 linked pages not read; details reached 4000 runes\n"
		if err != nil || len(items) != 1 || items[0].Details != want || notes.String() != wantNotes {
			t.Fatalf("%#v %q %v", items, notes.String(), err)
		}
		if fixture.requested("GET /pages/"+testID(21)) != 0 || fixture.requested("GET /blocks/"+testID(22)) != 0 {
			t.Fatal(fixture.requests)
		}
	})
	t.Run("redact before cut", func(t *testing.T) {
		fixture := &contextFixture{
			relations: map[string]object{"Spec": relationSchema("Spec")},
			links:     map[string][]string{"spec_id": {testID(20)}},
			pages:     map[string]contextPage{testID(20): {title: "Title " + testToken, body: []any{paragraph(strings.Repeat("x", 1490) + testToken)}}},
		}
		for _, custom := range []bool{false, true} {
			options := contextOptions("Spec")
			mask := "[redacted]"
			if custom {
				mask = "[masked]"
				options.Redact = func(text string) string { return strings.ReplaceAll(text, testToken, mask) }
			}
			items, err := fixture.client(t).Items(t.Context(), options, io.Discard)
			want := "[Spec] Title " + mask + "\n\n" + strings.Repeat("x", 1490) + mask
			if err != nil || len(items) != 1 || items[0].Details != want {
				t.Fatalf("%#v %v", items, err)
			}
		}
	})
}

func TestItemsContextRejectsInvalidProperty(t *testing.T) {
	for _, tc := range []struct{ name, property string }{{"missing", "Spec"}, {"rich_text", "Note"}, {"empty", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := &contextFixture{relations: map[string]object{"Note": {"id": "note_id", "type": "rich_text"}, "Docs": relationSchema("Docs")}}
			items, err := fixture.client(t).Items(t.Context(), contextOptions("Docs", tc.property), io.Discard)
			if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("%q", tc.property)) || items != nil || fixture.requested("POST") != 0 {
				t.Fatal(items, err, fixture.requests)
			}
		})
	}
}

func TestItemsContextUnsetUnchanged(t *testing.T) {
	run := func(relations map[string]object) ([]flow.BacklogItem, string, []string) {
		fixture := &contextFixture{relations: relations, links: map[string][]string{"spec_id": {testID(20)}}, rowBody: []any{paragraph("Row detail")},
			pages: map[string]contextPage{testID(20): {title: "Example spec", body: []any{paragraph("Linked detail")}}}}
		var notes bytes.Buffer
		items, err := fixture.client(t).Items(t.Context(), testItems(), &notes)
		if err != nil {
			t.Fatal(err)
		}
		return items, notes.String(), fixture.requests
	}
	plainItems, plainNotes, plainRequests := run(nil)
	items, notes, requests := run(map[string]object{"Spec": relationSchema("Spec")})
	if !reflect.DeepEqual(items, plainItems) || notes != plainNotes || !reflect.DeepEqual(requests, plainRequests) || items[0].Details != "Row detail" {
		t.Fatal(items, plainItems, requests, plainRequests)
	}
	for _, request := range requests {
		if strings.Contains(request, testID(20)) || strings.Contains(request, "spec_id") {
			t.Fatal(requests)
		}
	}
}
