package notion

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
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

func TestItemsExactQueryAndPropertyPagination(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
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
	for _, name := range []string{"missing property", "wrong property", "ready unknown", "done unknown", "overlap", "100 open"} {
		t.Run(name, func(t *testing.T) {
			options := testItems()
			properties := object{"Name": object{"id": "title", "type": "title"}}
			choices := []any{testOption("ready", "Ready"), testOption("done", "Done")}
			switch name {
			case "missing property":
				options.Rank = "Rank"
			case "wrong property":
				options.Rank = "Name"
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
			} else if err != nil || len(items) != count || reads != count || items[0].Title != "Untitled" {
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
