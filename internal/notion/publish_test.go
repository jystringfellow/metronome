package notion

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func transitions(t *testing.T, records ...flow.Transition) io.Reader {
	t.Helper()
	var input bytes.Buffer
	for _, record := range records {
		if err := json.NewEncoder(&input).Encode(record); err != nil {
			t.Fatal(err)
		}
	}
	return &input
}

func publishOptions(t *testing.T) PublishOptions {
	t.Helper()
	file := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(file, []byte("null"), 0600); err != nil {
		t.Fatal(err)
	}
	return PublishOptions{Database: testSource, Status: "Status", Mapping: DefaultMapping(), StateFile: file}
}

func transition(seq int64, kind string) flow.Transition {
	return flow.Transition{Seq: seq, Ref: "notion:" + testPage, Transition: kind}
}

func TestPublisherSliceDropPreservesPage(t *testing.T) {
	options := publishOptions(t)
	options.Links = "Links"
	options.Mapping["dropped"] = "Done"
	options.Mapping["slice_dropped"] = "Done"
	state, err := loadState(options.StateFile, testSource)
	if err != nil {
		t.Fatal(err)
	}
	state.Pages[compactID(testPage)] = entry{Seq: 1, Adopted: 1, Status: optionHash("ready"), Base: optionHash("ready"), Target: optionHash("progress")}
	if err := state.save(options.StateFile); err != nil {
		t.Fatal(err)
	}
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/data_sources/"+testSource {
			fixture(t, w, "status-schema")
			return
		}
		t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		w.WriteHeader(500)
	})
	first, second := transition(2, "dropped"), transition(2, "slice_dropped")
	first.SliceID, second.SliceID = "I1.1", "I1.2"
	first.PR, second.PR = &flow.TransitionPR{Repo: "acme/app", Number: 12}, &flow.TransitionPR{Repo: "acme/app", Number: 13}
	first.AdoptedSeq, second.AdoptedSeq = 5, 5
	for range 2 {
		if err := client.Publish(t.Context(), options, transitions(t, first, second), io.Discard, io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	got, err := loadState(options.StateFile, testSource)
	if err != nil || got.Seq != 2 || got.Done != 2 || !reflect.DeepEqual(got.Pages, state.Pages) {
		t.Fatal(got, err)
	}
}

func TestPublisherItemCompletionAfterSliceDrop(t *testing.T) {
	for _, kind := range []string{"dropped", "done"} {
		t.Run(kind, func(t *testing.T) {
			options := publishOptions(t)
			options.Mapping["dropped"] = "Done"
			state, err := loadState(options.StateFile, testSource)
			if err != nil {
				t.Fatal(err)
			}
			state.Pages[compactID(testPage)] = entry{Seq: 1, Status: optionHash("progress")}
			if err := state.save(options.StateFile); err != nil {
				t.Fatal(err)
			}
			reads, patches := 0, 0
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /data_sources/" + testSource:
					fixture(t, w, "status-schema")
				case "GET /pages/" + testPage:
					reads++
					testJSON(w, testRow(testPage, "status", testOption("progress", "In progress")))
				case "PATCH /pages/" + testPage:
					patches++
					data, _ := io.ReadAll(r.Body)
					if string(data) != `{"properties":{"status_id":{"status":{"id":"done"}}}}` {
						t.Errorf("unexpected patch: %s", data)
					}
					fixture(t, w, "status-patch")
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					w.WriteHeader(500)
				}
			})
			slice, item := transition(2, "dropped"), transition(2, kind)
			slice.SliceID = "I1.1"
			if kind == "done" {
				item.DroppedSlices = []string{"I1.1"}
			}
			for range 2 {
				if err := client.Publish(t.Context(), options, transitions(t, slice, item), io.Discard, io.Discard); err != nil {
					t.Fatal(err)
				}
			}
			got, err := loadState(options.StateFile, testSource)
			if err != nil || got.Seq != 2 || got.Done != 2 || len(got.Pages) != 0 || reads != 1 || patches != 1 {
				t.Fatal(got, err, reads, patches)
			}
		})
	}
}

func TestPublisherAdoptedAwayRetiresOnlyOlderPending(t *testing.T) {
	const other = "00000000-0000-0000-0000-000000000009"
	for _, test := range []struct {
		name, ref string
		departure int64
		retired   bool
	}{
		{"compact round trip", "NOTION:" + strings.ToUpper(compactID(testPage)), 8, true},
		{"equal sequence", "notion:" + testPage, 7, false},
		{"newer pending", "notion:" + testPage, 6, false},
		{"different namespace", testPage, 8, false},
		{"different page", "notion:" + other, 8, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			options := publishOptions(t)
			options.AdoptedAway = map[string]int64{test.ref: test.departure}
			state, err := loadState(options.StateFile, testSource)
			if err != nil {
				t.Fatal(err)
			}
			old := entry{Seq: 7, Base: optionHash("ready"), Target: optionHash("progress")}
			state.Pages[compactID(testPage)] = old
			if err := state.save(options.StateFile); err != nil {
				t.Fatal(err)
			}
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /data_sources/" + testSource:
					fixture(t, w, "status-schema")
				case "GET /pages/" + other:
					testJSON(w, testRow(other, "status", testOption("ready", "Ready")))
				case "PATCH /pages/" + other:
					if !test.retired {
						t.Error("patched Y despite unresolved pending X")
					}
					w.WriteHeader(500)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					w.WriteHeader(404)
				}
			})
			var notes bytes.Buffer
			record := flow.Transition{Seq: 10, Ref: "notion:" + other, Transition: "claimed", AdoptedSeq: 9}
			err = client.Publish(t.Context(), options, transitions(t, record), io.Discard, &notes)
			if err == nil || strings.Contains(err.Error(), "unresolved pending") == test.retired || strings.Contains(notes.String(), "retired") != test.retired {
				t.Fatalf("unexpected result: %v, %s", err, &notes)
			}
			loaded, err := loadState(options.StateFile, testSource)
			if err != nil {
				t.Fatal(err)
			}
			if test.retired {
				if _, exists := loaded.Pages[compactID(testPage)]; exists || loaded.Pages[compactID(other)].Adopted != 9 {
					t.Fatalf("cleanup was not persisted before another failed write: %+v", loaded)
				}
			} else if !reflect.DeepEqual(loaded.Pages, state.Pages) {
				t.Fatalf("publisher changed unresolved state: %+v", loaded)
			}
		})
	}
}

func TestPublisherAdoptedPageResetsOnlyItsBaseline(t *testing.T) {
	const other = "00000000000000000000000000000009"
	options := publishOptions(t)
	state, err := loadState(options.StateFile, testSource)
	if err != nil {
		t.Fatal(err)
	}
	key := compactID(testPage)
	state.Pages[key] = entry{Seq: 3, Adopted: 1, Status: optionHash("done")}
	state.Pages[other] = entry{Seq: 2, Status: optionHash("ready")}
	if err := state.save(options.StateFile); err != nil {
		t.Fatal(err)
	}
	patches := make(chan struct{}, 2)
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /data_sources/" + testSource:
			fixture(t, w, "status-schema")
		case "GET /pages/" + testPage:
			testJSON(w, testRow(testPage, "status", testOption("ready", "Ready")))
		case "PATCH /pages/" + testPage:
			patches <- struct{}{}
			testJSON(w, testRow(testPage, "status", testOption("progress", "In progress")))
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			w.WriteHeader(404)
		}
	})
	var notes bytes.Buffer
	for _, seq := range []int64{6, 7} {
		record := transition(seq, "claimed")
		record.AdoptedSeq = 5
		if err := client.Publish(t.Context(), options, transitions(t, record), io.Discard, &notes); err != nil {
			t.Fatal(err)
		}
	}
	loaded, err := loadState(options.StateFile, testSource)
	if err != nil || len(patches) != 1 || !strings.Contains(notes.String(), "changed outside Metronome") ||
		loaded.Pages[key].Adopted != 5 || loaded.Pages[other] != state.Pages[other] {
		t.Fatalf("unexpected baseline: %+v, patches=%d, notes=%s, %v", loaded, len(patches), &notes, err)
	}
}

func TestPublisherNotesInvalidNotionRefAndAdvances(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" && r.URL.Path == "/data_sources/"+testSource {
			fixture(t, w, "status-schema")
			return
		}
		t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		w.WriteHeader(http.StatusNotFound)
	})
	options := publishOptions(t)
	input := transitions(t,
		flow.Transition{Seq: 1, Ref: "notion:not-an-id", Transition: "claimed"},
		flow.Transition{Seq: 1, Ref: "acme-1", Transition: "claimed"},
	)
	var notes bytes.Buffer
	if err := client.Publish(t.Context(), options, input, io.Discard, &notes); err != nil {
		t.Fatal(err)
	}
	if want := "ignored transition 1: invalid Notion ref \"notion:not-an-id\"\n"; notes.String() != want {
		t.Errorf("notes = %q, want %q", notes.String(), want)
	}
	state, err := loadState(options.StateFile, testSource)
	if err != nil || state.Seq != 1 || state.Done != 2 {
		t.Fatalf("saved progress = (%d, %d), want (1, 2): %v", state.Seq, state.Done, err)
	}
}

func TestPublisherStatusAndSelectPatchBodies(t *testing.T) {
	for _, kind := range []string{"status", "select"} {
		t.Run(kind, func(t *testing.T) {
			patches := 0
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /data_sources/" + testSource:
					fixture(t, w, kind+"-schema")
				case "GET /pages/" + testPage:
					if kind == "status" {
						fixture(t, w, "page")
					} else {
						testJSON(w, testRow(testPage, kind, nil))
					}
				case "PATCH /pages/" + testPage:
					patches++
					data, _ := io.ReadAll(r.Body)
					if want := fmt.Sprintf(`{"properties":{"status_id":{"%s":{"id":"progress"}}}}`, kind); string(data) != want {
						t.Errorf("PATCH: %s", data)
					}
					fixture(t, w, kind+"-patch")
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					w.WriteHeader(404)
				}
			})
			var out bytes.Buffer
			if err := client.Publish(t.Context(), publishOptions(t), transitions(t, transition(1, "claimed")), &out, io.Discard); err != nil || patches != 1 || !strings.Contains(out.String(), "In progress") {
				t.Fatal(err, patches, out.String())
			}
		})
	}
}

func TestPublisherStartupValidation(t *testing.T) {
	for _, tt := range []struct {
		name, links, want string
		mapping           map[string]string
	}{
		{name: "unknown target", mapping: map[string]string{"claimed": "Invalid"}, want: "is not an option"},
		{name: "planning without ready", mapping: map[string]string{"planning": "In progress"}, want: "planning is mapped without ready"},
		{name: "planning with ready disabled", mapping: map[string]string{"planning": "In progress", "ready": ""}, want: "planning is mapped without ready"},
		{name: "planning with invalid ready", mapping: map[string]string{"planning": "In progress", "ready": "Invalid"}, want: "is not an option"},
		{name: "planning and ready", mapping: map[string]string{"planning": "In progress", "ready": "Ready"}},
		{name: "invalid links", links: "Name", want: "rich_text"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			options := publishOptions(t)
			options.Links = tt.links
			for transition, target := range tt.mapping {
				options.Mapping[transition] = target
			}
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/data_sources/"+testSource {
					t.Errorf("unexpected request: %s", r.URL)
				}
				fixture(t, w, "status-schema")
			})
			if tt.want == "" {
				if err := client.Publish(t.Context(), options, strings.NewReader(""), io.Discard, io.Discard); err != nil {
					t.Fatal(err)
				}
			} else if err := client.Publish(t.Context(), options, strings.NewReader("not JSON"), io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatal(err)
			}
		})
	}
}

func TestPublisherReplayAndLostState(t *testing.T) {
	for _, tt := range []struct {
		name, kind, status, base, target, live, later string
		wantPatch, wantNote, laterPatch               bool
	}{
		{name: "pending applied", status: "ready", base: "ready", target: "progress", live: "progress", later: "done", laterPatch: true},
		{name: "pending not applied", status: "ready", base: "ready", target: "progress", live: "ready", wantPatch: true},
		{name: "third value with base", status: "ready", base: "ready", target: "progress", live: "done", wantNote: true, later: "done"},
		{name: "third value with null base", status: "none", base: "none", target: "progress", live: "done", wantNote: true, later: "done"},
		{name: "third value with null select base", kind: "select", status: "none", base: "none", target: "progress", live: "done", wantNote: true, later: "done"},
		{name: "third value without committed status", base: "ready", target: "progress", live: "done", wantNote: true, later: "done"},
		{name: "lost write equals target but older baseline", status: "ready", live: "progress", wantNote: true, later: "done"},
		{name: "no baseline already target", live: "progress", later: "done", laterPatch: true},
		{name: "no baseline different live", live: "ready", wantPatch: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			options := publishOptions(t)
			state, err := loadState(options.StateFile, testSource)
			if err != nil {
				t.Fatal(err)
			}
			hash := func(value string) string {
				if value == "" || value == "none" {
					return value
				}
				return optionHash(value)
			}
			state.Pages[compactID(testPage)] = entry{Seq: 1, Status: hash(tt.status), Base: hash(tt.base), Target: hash(tt.target)}
			if err := state.save(options.StateFile); err != nil {
				t.Fatal(err)
			}
			live := tt.live
			kind := tt.kind
			if kind == "" {
				kind = "status"
			}
			patches := 0
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /data_sources/" + testSource:
					fixture(t, w, kind+"-schema")
				case "GET /pages/" + testPage:
					testJSON(w, testRow(testPage, kind, testOption(live, live)))
				case "PATCH /pages/" + testPage:
					patches++
					var body struct {
						Properties map[string]map[string]option
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					live = body.Properties["status_id"][kind].ID
					testJSON(w, testRow(testPage, kind, testOption(live, live)))
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					w.WriteHeader(404)
				}
			})
			var notes bytes.Buffer
			err = client.Publish(t.Context(), options, transitions(t, transition(1, "claimed")), io.Discard, &notes)
			if err != nil || (patches == 1) != tt.wantPatch || patches > 1 || (notes.Len() != 0) != tt.wantNote || (tt.wantNote && !strings.Contains(notes.String(), "left alone")) {
				t.Fatal(err, patches, notes.String())
			}
			loaded, err := loadState(options.StateFile, testSource)
			if err != nil || loaded.Pages[compactID(testPage)].Target != "" {
				t.Fatal(loaded, err)
			}
			if tt.later != "" {
				before := patches
				notes.Reset()
				err = client.Publish(t.Context(), options, transitions(t, transition(2, tt.later)), io.Discard, &notes)
				if err != nil || (patches-before == 1) != tt.laterPatch || patches-before > 1 || (tt.wantNote && !strings.Contains(notes.String(), "left alone")) {
					t.Fatal(err, patches-before, notes.String())
				}
			}
		})
	}
}

func TestPublisherLinks(t *testing.T) {
	for _, name := range []string{"empty", "existing exact body", "98", "99", "100", "mention", "400 then replay"} {
		t.Run(name, func(t *testing.T) {
			const other = `{"type":"text","text":{"content":"acme/app#123","link":{"url":"https://github.com/acme/app/pull/123"}},"annotations":{"bold":true}}`
			const newline = `{"type":"text","text":{"content":"\n"}}`
			const link = `{"type":"text","text":{"content":"acme/app#12","link":{"url":"https://github.com/acme/app/pull/12"}}}`
			values := []any{}
			var count int
			switch name {
			case "existing exact body":
				count = 1
			case "98":
				count = 98
			case "99":
				count = 99
			case "100":
				count = 100
			case "mention":
				values = append(values, json.RawMessage(`{"type":"mention","mention":{"type":"date"}}`))
			}
			for range count {
				values = append(values, json.RawMessage(other))
			}
			statusCalls, linkCalls := 0, 0
			live := "ready"
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /data_sources/" + testSource:
					fixture(t, w, "status-schema")
				case "GET /pages/" + testPage:
					testJSON(w, testRow(testPage, "status", testOption(live, live)))
				case "GET /pages/" + testPage + "/properties/links_id":
					var items []any
					for _, value := range values {
						items = append(items, testProperty("rich_text", value))
					}
					testJSON(w, queryList(items...))
				case "PATCH /pages/" + testPage:
					data, _ := io.ReadAll(r.Body)
					if bytes.Contains(data, []byte(`"status_id"`)) {
						statusCalls++
						live = "progress"
						fixture(t, w, "status-patch")
						return
					}
					linkCalls++
					var body struct {
						Properties map[string]struct {
							RichText []any `json:"rich_text"`
						}
					}
					if err := json.Unmarshal(data, &body); err != nil {
						t.Error(err)
					}
					want := []string{}
					for range count {
						want = append(want, other)
					}
					if count > 0 {
						want = append(want, newline)
					}
					want = append(want, link)
					var expected any
					_ = json.Unmarshal([]byte(`{"properties":{"links_id":{"rich_text":[`+strings.Join(want, ",")+`]}}}`), &expected)
					var got any
					_ = json.Unmarshal(data, &got)
					if !reflect.DeepEqual(got, expected) {
						t.Errorf("incorrect links PATCH: %s", data)
					}
					if name == "400 then replay" && linkCalls == 1 {
						w.WriteHeader(400)
						return
					}
					values = body.Properties["links_id"].RichText
					fixture(t, w, "links-patch")
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					w.WriteHeader(404)
				}
			})
			options := publishOptions(t)
			options.Links = "Links"
			record := transition(1, "claimed")
			record.PR = &flow.TransitionPR{Repo: "acme/app", Number: 12}
			var notes bytes.Buffer
			run := func() error { return client.Publish(t.Context(), options, transitions(t, record), io.Discard, &notes) }
			err := run()
			switch name {
			case "400 then replay":
				if err == nil || !strings.Contains(err.Error(), testPage) || !strings.Contains(err.Error(), "--skip-page") || run() != nil || statusCalls != 1 || linkCalls != 2 {
					t.Fatal(err, statusCalls, linkCalls)
				}
			case "99", "100", "mention":
				if err != nil || statusCalls != 1 || linkCalls != 0 || !strings.Contains(notes.String(), "left unchanged") {
					t.Fatal(err, statusCalls, linkCalls, notes.String())
				}
			default:
				record.Seq++
				if err != nil || run() != nil || statusCalls != 1 || linkCalls != 1 {
					t.Fatal(err, statusCalls, linkCalls)
				}
			}
		})
	}
}

func TestPublisherMembershipAndPageFailures(t *testing.T) {
	for _, name := range []string{"foreign", "partial", "parent", "missing status", "wrong type", "GET 403", "GET 404", "read 403", "read 404", "status 403", "status 404", "links 403", "links 404"} {
		t.Run(name, func(t *testing.T) {
			options := publishOptions(t)
			options.Links = "Links"
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				fail := func(stage string) bool {
					for _, code := range []int{403, 404} {
						if name == fmt.Sprintf("%s %d", stage, code) {
							w.WriteHeader(code)
							return true
						}
					}
					return false
				}
				switch r.Method + " " + r.URL.Path {
				case "GET /data_sources/" + testSource:
					fixture(t, w, "status-schema")
				case "GET /pages/" + testPage:
					if fail("GET") {
						return
					}
					row := testRow(testPage, "status", testOption("ready", "Ready"))
					switch name {
					case "foreign":
						row["parent"].(object)["data_source_id"] = testID(10)
						row["properties"] = object{}
					case "partial":
						delete(row, "properties")
					case "parent":
						row["parent"].(object)["type"] = "database_id"
					case "missing status":
						row["properties"] = object{}
					case "wrong type":
						row["properties"].(object)["Status"].(object)["type"] = "select"
					}
					testJSON(w, row)
				case "GET /pages/" + testPage + "/properties/links_id":
					if !fail("read") {
						testJSON(w, queryList())
					}
				case "PATCH /pages/" + testPage:
					data, _ := io.ReadAll(r.Body)
					if bytes.Contains(data, []byte(`"status_id"`)) {
						if !fail("status") {
							fixture(t, w, "status-patch")
						}
					} else if !fail("links") {
						t.Error("unexpected links PATCH")
						w.WriteHeader(500)
					}
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					w.WriteHeader(404)
				}
			})
			record := transition(1, "claimed")
			record.PR = &flow.TransitionPR{Repo: "acme/app", Number: 12}
			var notes bytes.Buffer
			err := client.Publish(t.Context(), options, transitions(t, record), io.Discard, &notes)
			if name == "foreign" {
				state, readErr := loadState(options.StateFile, testSource)
				if err != nil || readErr != nil || !strings.Contains(notes.String(), "different data source") || len(state.Ring) != 1 || state.Done != 1 {
					t.Fatal(err, readErr, notes.String(), state)
				}
			} else if err == nil || !strings.Contains(err.Error(), testPage) || !strings.Contains(err.Error(), "--skip-page") {
				t.Fatal(err)
			}
		})
	}
}

func TestPublisherSameSequenceProgress(t *testing.T) {
	const total = 500
	const failsAt = 300
	records := make([]flow.Transition, total)
	for index := range records {
		records[index] = flow.Transition{Seq: 12, Ref: "notion:" + testID(index+1), Transition: "claimed"}
	}
	var reads []string
	fail := true
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/data_sources/"+testSource {
			fixture(t, w, "status-schema")
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/pages/")
		if r.Method != "GET" {
			t.Errorf("unexpected %s %s", r.Method, r.URL)
		}
		reads = append(reads, id)
		if fail && id == testID(failsAt) {
			w.WriteHeader(404)
			return
		}
		testJSON(w, testRow(id, "status", testOption("progress", "In progress")))
	})
	options := publishOptions(t)
	if err := client.Publish(t.Context(), options, transitions(t, records...), io.Discard, io.Discard); err == nil || len(reads) != failsAt {
		t.Fatal(err, len(reads))
	}
	reads, fail = nil, false
	if err := client.Publish(t.Context(), options, transitions(t, records...), io.Discard, io.Discard); err != nil || len(reads) != total-failsAt+1 {
		t.Fatal(err, len(reads))
	}
	for index, id := range reads {
		if id != testID(failsAt+index) {
			t.Fatal(index, id)
		}
	}
}

func TestPublisherStateBoundsAndEviction(t *testing.T) {
	state := publishState{Version: 1, Source: compactID(testSource), Seq: math.MaxInt64, Done: math.MaxInt, Pages: map[string]entry{}}
	maximal := entry{Seq: math.MaxInt64, Status: "aaaaaaaaaaaa", Base: "bbbbbbbbbbbb", Target: "cccccccccccc"}
	key := compactID(testID(1))
	for _, check := range []struct {
		value any
		limit int
	}{
		{state, 128}, {map[string]entry{key: maximal}, 160}, {acknowledgement{math.MaxInt64, key, "foreign"}, 120},
	} {
		data, err := json.Marshal(check.value)
		if err != nil || len(data) > check.limit {
			t.Fatal(string(data), err)
		}
	}
	maximal.Seq = 0
	state.put(key, maximal)
	for index := 2; index <= maxEntries+1; index++ {
		state.put(compactID(testID(index)), entry{Seq: int64(index), Status: "aaaaaaaaaaaa"})
	}
	if _, ok := state.Pages[compactID(testID(2))]; ok || state.Pages[key].Target == "" || len(state.Pages) != maxEntries {
		t.Fatal("incorrect eviction")
	}
	for index := range maxRing + 1 {
		state.acknowledge(int64(index), testID(index+2), "skip")
	}
	if len(state.Ring) != maxRing || state.Ring[0].Seq != 1 {
		t.Fatal(state.Ring)
	}
	state.acknowledge(100, testID(1), "skip")
	if page := state.Pages[key]; page.Target != "" || page.Base != "" || page.Status != maximal.Target {
		t.Fatal(page)
	}
	options := publishOptions(t)
	if err := state.save(options.StateFile); err != nil {
		t.Fatal(err)
	}
	state.Pages[key] = maximal
	state.Pages[compactID(testID(3))] = maximal
	if err := state.save(options.StateFile); err != nil {
		t.Fatal(err)
	}
	if _, err := loadState(options.StateFile, testSource); err == nil {
		t.Fatal("accepted two pending entries")
	}
}
