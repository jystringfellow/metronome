package ado

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

const (
	claimRecord = `{"seq":1,"item_id":"I3","slice_id":"I3.1","ref":"AB#12","transition":"claimed"}` + "\n"
	prRecord    = `{"seq":2,"item_id":"I3","slice_id":"I3.1","ref":"AB#12","transition":"pr_open","pr":{"repo":"acme/app","number":12}}` + "\n"
	doneRecord  = `{"seq":3,"item_id":"I3","ref":"AB#12","transition":"done"}` + "\n"
	prURL       = "https://github.com/acme/app/pull/12"
	claimTag    = "metronome:claimed:laptop-a"
)

func fixtureItem(rev int, project, state, assigned, tags, link string) string {
	identity := "null"
	if assigned != "" {
		identity = fmt.Sprintf(`{"uniqueName":%q}`, assigned)
	}
	relations := "[]"
	if link != "" {
		relations = fmt.Sprintf(`[{"rel":"Hyperlink","url":%q}]`, link)
	}
	return fmt.Sprintf(`{"id":12,"rev":%d,"fields":{"System.TeamProject":%q,"System.State":%q,"System.Title":"Export","System.AssignedTo":%s,"System.Tags":%q},"relations":%s}`, rev, project, state, identity, tags, relations)
}

func withoutRelations(item string) string {
	fields, _, _ := strings.Cut(item, `,"relations":`)
	return fields + "}"
}

type azExchange struct {
	body, response string
	fail           bool
}

func batch(item string) azExchange {
	return azExchange{body: `{"ids":[12],"$expand":"relations","errorPolicy":"fail"}`, response: `{"count":1,"value":[` + item + `]}`}
}

func fakePublishAZ(t *testing.T, exchanges ...azExchange) AZ {
	t.Helper()
	var files []string
	index := 0
	t.Cleanup(func() {
		if index != len(exchanges) {
			t.Errorf("used %d of %d exchanges", index, len(exchanges))
		}
		for _, file := range files {
			if _, err := os.Stat(file); !os.IsNotExist(err) {
				t.Errorf("request remains: %v", err)
			}
		}
	})
	return AZ{Run: func(_ context.Context, args ...string) ([]byte, error) {
		if index >= len(exchanges) {
			t.Fatalf("unexpected az call: %v", args)
		}
		exchange := exchanges[index]
		index++
		fileIndex := slices.Index(args, "--in-file")
		if fileIndex < 0 {
			t.Fatal(args)
		}
		file := args[fileIndex+1]
		files = append(files, file)
		info, err := os.Stat(file)
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatal(info, err)
		}
		want := []string{"devops", "invoke", "--org", "https://dev.azure.com/example", "--area", "wit", "--resource"}
		if strings.HasPrefix(exchange.body, "[") {
			want = append(want, "workitems", "--route-parameters", "project=acme", "id=12", "type=/../12", "--http-method", "PATCH", "--in-file", file, "--media-type", "application/json-patch+json")
		} else {
			want = append(want, "workitemsbatch", "--route-parameters", "project=acme", "--http-method", "POST", "--in-file", file)
		}
		want = append(want, "--api-version", "7.1", "--detect", "false", "--output", "json", "--debug")
		if !slices.Equal(args, want) {
			t.Fatal(args, want)
		}
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var got, expected any
		if err := json.Unmarshal(data, &got); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(exchange.body), &expected); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, expected) {
			t.Fatalf("patch/body got %s; want %s", data, exchange.body)
		}
		if exchange.fail {
			return []byte("pat-token-example"), errors.New("pat-token-example")
		}
		return []byte(exchange.response), nil
	}}
}

func publishOptions(t *testing.T, state string) PublishOptions {
	t.Helper()
	file := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(file, []byte(state), 0600); err != nil {
		t.Fatal(err)
	}
	mapping, _ := ProcessMapping("scrum")
	return PublishOptions{Org: "https://dev.azure.com/example", Project: "acme", Instance: "laptop-a", Assignee: "pat@example.com", StateFile: file, Mapping: mapping}
}

func publishRound(t *testing.T, az AZ, options PublishOptions, input string) (string, string, error) {
	t.Helper()
	var out, notes bytes.Buffer
	err := az.Publish(t.Context(), options, strings.NewReader(input), &out, &notes)
	return out.String(), notes.String(), err
}

const claimPatch = `[{"op":"test","path":"/rev","value":3},{"op":"add","path":"/fields/System.Tags","value":"export; metronome:claimed:laptop-a"},{"op":"add","path":"/fields/System.AssignedTo","value":"pat@example.com"},{"op":"add","path":"/fields/System.State","value":"Committed"}]`
const linkPatch = `[{"op":"test","path":"/rev","value":4},{"op":"add","path":"/relations/-","value":{"rel":"Hyperlink","url":"https://github.com/acme/app/pull/12","attributes":{"comment":"Metronome slice I3.1"}}}]`
const releasePatch = `[{"op":"test","path":"/rev","value":5},{"op":"add","path":"/fields/System.State","value":"Done"},{"op":"add","path":"/fields/System.Tags","value":"export"},{"op":"add","path":"/fields/System.AssignedTo","value":""}]`

const featureMetadata = `{"name":"Feature","states":[{"name":"New","color":"ffffff"},{"name":"In Progress"},{"name":"Done"}],"transitions":{"":[{"to":"New"}]}}`

func typedFixtureItem(id, rev int, state, tags, itemType string) string {
	item := strings.Replace(fixtureItem(rev, "acme", state, "", tags, ""), `"id":12`, fmt.Sprintf(`"id":%d`, id), 1)
	return strings.Replace(item, `"System.Title"`, fmt.Sprintf(`"System.WorkItemType":%q,"System.Title"`, itemType), 1)
}

func TestADOInvalidStateIsolation(t *testing.T) {
	for _, fallbackFails := range []bool{false, true} {
		t.Run(fmt.Sprint(fallbackFails), func(t *testing.T) {
			options := publishOptions(t, `{"items":{"AB#12":{"state":"New","baseline":"takeover"}}}`)
			patches, metadata := 0, 0
			az := AZ{Run: func(_ context.Context, args ...string) ([]byte, error) {
				switch args[7] {
				case "workitemsbatch":
					return []byte(`{"count":3,"value":[` + strings.Join([]string{
						typedFixtureItem(12, 3, "New", "export", " Feature "),
						typedFixtureItem(13, 3, "New", claimTag, "feature"),
						typedFixtureItem(14, 3, "New", claimTag, "Product Backlog Item"),
					}, ",") + `]}`), nil
				case "workitemtypes":
					metadata++
					if !slices.Contains(args, "type=Feature") || !slices.Contains(args, "project=acme") || !slices.Contains(args, "GET") {
						t.Fatal(args)
					}
					return []byte(featureMetadata), nil
				case "workitems":
					patches++
					data, err := os.ReadFile(args[slices.Index(args, "--in-file")+1])
					if err != nil || !bytes.HasPrefix(data, []byte(`[{"op":"test","path":"/rev","value":3}`)) {
						t.Fatal(string(data), err)
					}
					switch patches {
					case 1:
						for _, path := range []string{"/fields/System.State", "/fields/System.Tags", "/fields/System.AssignedTo", "/relations/-"} {
							if !bytes.Contains(data, []byte(path)) {
								t.Fatal(string(data), path)
							}
						}
					case 2:
						if bytes.Contains(data, []byte("System.State")) || !bytes.Contains(data, []byte("/relations/-")) ||
							!bytes.Contains(data, []byte("System.Tags")) || !bytes.Contains(data, []byte("System.AssignedTo")) {
							t.Fatal(string(data))
						}
						if !fallbackFails {
							return []byte(withoutRelations(fixtureItem(4, "acme", "New", options.Assignee, claimTag, ""))), nil
						}
					case 3, 4:
						if !bytes.Contains(data, []byte(`{"op":"add","path":"/fields/System.State","value":"Committed"}`)) {
							t.Fatal(string(data))
						}
						if patches == 4 {
							return []byte(typedFixtureItem(14, 4, "Committed", claimTag, "Product Backlog Item")), nil
						}
					default:
						t.Fatal(args)
					}
					return nil, &exec.ExitError{}
				default:
					t.Fatal(args)
					return nil, nil
				}
			}}
			input := strings.TrimSpace(claimRecord)
			input = strings.TrimSuffix(input, "}") + `,"pr":{"repo":"acme/app","number":12}}` + "\n" +
				`{"seq":2,"item_id":"I4","ref":"AB#13","transition":"adopted"}` + "\n" +
				`{"seq":3,"item_id":"I5","ref":"AB#14","transition":"adopted"}` + "\n"
			out, notes, err := publishRound(t, az, options, input)
			state, stateErr := loadPublishState(options.StateFile)
			if stateErr != nil || metadata != 1 {
				t.Fatal(stateErr, metadata)
			}
			if fallbackFails {
				if err == nil || patches != 2 || state.Seq != 0 || out != "" || notes != "" {
					t.Fatal(err, patches, state, out, notes)
				}
				return
			}
			entry := state.Items["AB#12"]
			if err != nil || patches != 4 || state.Seq != 3 || entry.State != "New" || entry.Baseline != "takeover" || entry.Assigned != options.Assignee || len(entry.Linked) != 1 ||
				strings.Contains(out, "set AB#12") || strings.Contains(out, "set AB#13") || !strings.Contains(out, "linked AB#12") || !strings.Contains(out, "set AB#14 Committed") ||
				!strings.Contains(notes, "AB#12: invalid State") || !strings.Contains(notes, "AB#13: invalid State") {
				t.Fatal(err, patches, state, out, notes)
			}
		})
	}
}

func TestADOStateFailureBoundaries(t *testing.T) {
	const allowed = `{"name":"Feature","states":[{"name":"New"},{"name":"Committed"}],"transitions":{"":[{"to":"New"}],"NEW":[{"to":"COMMITTED"}]}}`
	const blocked = `{"name":"Feature","states":[{"name":"New"},{"name":"Committed"}],"transitions":{"":[{"to":"New"}],"NEW":[]}}`
	for _, tc := range []struct {
		name, kind, transition, patchError, metadata string
		reads, metadataReads, rev                    int
		changed, multi, confirmed                    bool
	}{
		{"allowed state denied", "Feature", "adopted", "exit", allowed, 1, 1, 3, false, false, false},
		{"allowed state transient multi-op", "Feature", "claimed", "exit", allowed, 1, 1, 3, false, true, false},
		{"unclassified", "Feature", "adopted", "plain", blocked, 1, 0, 3, false, false, false},
		{"command missing", "Feature", "claimed", "setup", blocked, 1, 0, 3, false, true, false},
		{"canceled", "Feature", "claimed", "cancel", blocked, 1, 0, 3, false, true, false},
		{"invalid response", "Feature", "claimed", "invalid", blocked, 1, 0, 3, false, true, false},
		{"inconsistent response", "Feature", "claimed", "inconsistent", blocked, 1, 0, 3, false, true, false},
		{"non-state", "Feature", "pr_open", "exit", blocked, 1, 0, 3, false, false, false},
		{"missing type", "", "adopted", "exit", blocked, 1, 0, 3, false, false, false},
		{"missing revision", "Feature", "claimed", "exit", blocked, 1, 0, 0, false, true, false},
		{"metadata failed", "Feature", "adopted", "exit", "", 1, 1, 3, false, false, false},
		{"empty metadata", "Feature", "adopted", "exit", `{"states":[]}`, 1, 1, 3, false, false, false},
		{"whitespace transition key", "Feature", "adopted", "exit", strings.Replace(featureMetadata, `"":`, `" ":`, 1), 1, 1, 3, false, false, false},
		{"duplicate transition key", "Feature", "adopted", "exit", strings.Replace(blocked, `"NEW":[]`, `"NEW":[],"new":[]`, 1), 1, 1, 3, false, false, false},
		{"wrong metadata type", "Feature", "adopted", "exit", strings.Replace(featureMetadata, "Feature", "Task", 1), 1, 1, 3, false, false, false},
		{"missing transition entry", "Feature", "adopted", "exit", strings.Replace(blocked, "NEW", "Other", 1), 1, 1, 3, false, false, false},
		{"forbidden, stable reread", "Feature", "adopted", "exit", blocked, 2, 1, 3, false, false, true},
		{"forbidden, stale reread", "Feature", "adopted", "exit", blocked, 2, 1, 3, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			options := publishOptions(t, "null")
			reads, patches, metadata := 0, 0, 0
			az := AZ{Run: func(_ context.Context, args ...string) ([]byte, error) {
				switch args[7] {
				case "workitemsbatch":
					reads++
					rev, tags := tc.rev, claimTag
					if tc.multi {
						tags = ""
					}
					if reads == 2 && tc.changed {
						rev++
					}
					return []byte(batch(typedFixtureItem(12, rev, "New", tags, tc.kind)).response), nil
				case "workitemtypes":
					metadata++
					if tc.metadata == "" {
						return nil, &exec.ExitError{}
					}
					return []byte(tc.metadata), nil
				case "workitems":
					patches++
					switch tc.patchError {
					case "plain":
						return nil, errors.New("test runner failure")
					case "setup":
						return nil, exec.ErrNotFound
					case "cancel":
						cancel()
					case "invalid":
						return []byte(`{`), nil
					case "inconsistent":
						return []byte(typedFixtureItem(12, tc.rev, "New", claimTag, tc.kind)), nil
					}
					return nil, &exec.ExitError{}
				default:
					t.Fatal(args)
					return nil, nil
				}
			}}
			var out, notes bytes.Buffer
			input := strings.Replace(claimRecord, `"claimed"`, fmt.Sprintf(`%q`, tc.transition), 1)
			if tc.transition == "pr_open" {
				input = prRecord
			}
			err := az.Publish(ctx, options, strings.NewReader(input), &out, &notes)
			wantPatches := 1
			if tc.rev == 0 {
				wantPatches = 0
			}
			if (err == nil) != tc.confirmed || patches != wantPatches || reads != tc.reads || metadata != tc.metadataReads || out.Len() != 0 ||
				strings.Contains(notes.String(), "AB#12: invalid State") != tc.confirmed {
				t.Fatal(err, patches, reads, metadata, out.String(), notes.String())
			}
		})
	}
}

func TestADOCreationTransitionDoesNotRestrictUpdate(t *testing.T) {
	info, err := parseWorkItemType([]byte(featureMetadata))
	if err != nil {
		t.Fatal(err)
	}
	item := WorkItem{Project: "acme", Type: "Feature"}
	types := workItemTypes{{item.Project, item.Type}: info}
	if (AZ{}).invalidState(t.Context(), PublishOptions{}, types, item, "In Progress", false) {
		t.Fatal("creation transition treated as a restriction on an update")
	}
}

func TestADOStateMapTypeReplacesFallback(t *testing.T) {
	options := PublishOptions{Mapping: map[string]string{"claimed": "Committed", "done": "Done"}, TypeMapping: map[string]map[string]string{
		"Feature": {"claimed": "In Progress"}, "Taſk": {},
	}}
	for _, tc := range []struct{ kind, transition, state string }{
		{"feature", "claimed", "In Progress"}, {"FEATURE", "done", ""}, {"Task", "claimed", ""}, {"Bug", "claimed", "Committed"}, {"", "done", "Done"},
	} {
		if state := options.targetState(tc.kind, tc.transition); state != tc.state {
			t.Errorf("%+v: got %q", tc, state)
		}
	}
}

func TestADOPublishLifecycle(t *testing.T) {
	options := publishOptions(t, "null")
	az := fakePublishAZ(t,
		batch(fixtureItem(3, "acme", "New", "", "export", "")),
		azExchange{body: claimPatch, response: fixtureItem(4, "acme", "Committed", "pat@example.com", "export; "+claimTag, "")},
		azExchange{body: linkPatch, response: fixtureItem(5, "acme", "Committed", "pat@example.com", "export; "+claimTag, prURL)},
		azExchange{body: releasePatch, response: fixtureItem(6, "acme", "Done", "", "export", prURL)},
	)
	input := claimRecord + prRecord + doneRecord
	out, notes, err := publishRound(t, az, options, input)
	if err != nil || notes != "" || out != "claimed AB#12\nassigned AB#12 pat@example.com\nset AB#12 Committed\nlinked AB#12 acme/app#12\nset AB#12 Done\nreleased AB#12\n" {
		t.Fatal(out, notes, err)
	}
	state, err := loadPublishState(options.StateFile)
	if err != nil || len(state.Items) != 0 || state.Seq != 3 || !slices.Equal(state.Completed, []string{"I3//done"}) {
		t.Fatal(state, err)
	}
	if out, notes, err := publishRound(t, fakePublishAZ(t), options, input); err != nil || out != "" || notes != "" {
		t.Fatal(out, notes, err)
	}
}

func TestADOPublishExisting(t *testing.T) {
	options := publishOptions(t, "null")
	az := fakePublishAZ(t, batch(fixtureItem(3, "ACME", "committed", "PAT@example.com", strings.ToUpper(claimTag), strings.ToUpper(prURL))))
	out, notes, err := publishRound(t, az, options, claimRecord+strings.ReplaceAll(claimRecord, `"slice_id":"I3.1"`, `"slice_id":"I3.2"`)+prRecord)
	if err != nil || out != "" || notes != "" {
		t.Fatal(out, notes, err)
	}
	state, err := loadPublishState(options.StateFile)
	entry := state.Items["AB#12"]
	if err != nil || entry.Assigned != "" || entry.State != "Committed" || !slices.Equal(entry.Linked, []string{"acme/app#12"}) {
		t.Fatal(state, err)
	}
}

func TestADOPublishExistingLinkAfterPatchWithoutRelations(t *testing.T) {
	options := publishOptions(t, "null")
	az := fakePublishAZ(t,
		batch(fixtureItem(3, "acme", "New", "", "export", strings.ToUpper(prURL))),
		azExchange{body: claimPatch, response: withoutRelations(fixtureItem(4, "acme", "Committed", "pat@example.com", "export; "+claimTag, ""))},
	)
	out, notes, err := publishRound(t, az, options, claimRecord+prRecord)
	if err != nil || notes != "" || out != "claimed AB#12\nassigned AB#12 pat@example.com\nset AB#12 Committed\n" {
		t.Fatal(out, notes, err)
	}
	state, err := loadPublishState(options.StateFile)
	if err != nil || state.Seq != 2 || !slices.Equal(state.Items["AB#12"].Linked, []string{"acme/app#12"}) {
		t.Fatal(state, err)
	}
}

func TestADOPublishNewLinkAfterPatchWithoutRelations(t *testing.T) {
	options := publishOptions(t, "null")
	otherLink := "https://github.com/acme/app/pull/11"
	item := WorkItem{ID: 12, Rev: 4, Project: "acme", Type: "Feature", State: "Committed", Links: []string{otherLink}}
	az := fakePublishAZ(t, azExchange{body: linkPatch, response: withoutRelations(fixtureItem(5, "acme", "Committed", "", "export", ""))})
	var record flow.Transition
	if err := json.Unmarshal([]byte(prRecord), &record); err != nil {
		t.Fatal(err)
	}
	var out, notes bytes.Buffer
	updated, entry, err := az.publishRecord(t.Context(), options, workItemTypes{}, item, publishedItem{}, record, &out, &notes)
	if err != nil || updated.Type != item.Type || !slices.Equal(updated.Links, []string{otherLink, prURL}) || !slices.Equal(entry.Linked, []string{"acme/app#12"}) || notes.Len() != 0 {
		t.Fatal(updated, entry, notes.String(), err)
	}
}

func TestADOPublishHumanEdits(t *testing.T) {
	for _, current := range []string{"Approved", "Done"} {
		t.Run(current, func(t *testing.T) {
			options := publishOptions(t, `{"items":{"AB#12":{"state":"Committed","assigned":"pat@example.com"}}}`)
			az := fakePublishAZ(t, batch(fixtureItem(3, "acme", current, "rev@example.com", "export; "+claimTag, "")), azExchange{body: `[{"op":"test","path":"/rev","value":3},{"op":"add","path":"/fields/System.Tags","value":"export"}]`, response: fixtureItem(4, "acme", current, "rev@example.com", "export", "")})
			_, notes, err := publishRound(t, az, options, doneRecord)
			if err != nil || !strings.Contains(notes, "changed since Metronome set Committed") || !strings.Contains(notes, "assigned to rev@example.com; left alone") {
				t.Fatal(notes, err)
			}
		})
	}
}

func TestADOPublishHumanUnassignment(t *testing.T) {
	options := publishOptions(t, `{"items":{"AB#12":{"state":"Committed","assigned":"pat@example.com"}}}`)
	az := fakePublishAZ(t,
		batch(fixtureItem(3, "acme", "Committed", "", "export; "+claimTag, "")),
		azExchange{body: `[{"op":"test","path":"/rev","value":3},{"op":"add","path":"/fields/System.State","value":"Done"},{"op":"add","path":"/fields/System.Tags","value":"export"}]`, response: fixtureItem(4, "acme", "Done", "", "export", "")},
	)
	out, notes, err := publishRound(t, az, options, claimRecord+doneRecord)
	if err != nil || notes != "AB#12 is unassigned; left alone\n" || out != "set AB#12 Done\nreleased AB#12\n" {
		t.Fatal(out, notes, err)
	}
	state, err := loadPublishState(options.StateFile)
	if err != nil || state.Seq != 3 || len(state.Items) != 0 {
		t.Fatal(state, err)
	}
}

func TestADOPublishAdopted(t *testing.T) {
	options := publishOptions(t, "null")
	input := strings.ReplaceAll(prRecord, `"pr_open"`, `"adopted"`)
	az := fakePublishAZ(t,
		batch(fixtureItem(3, "acme", "New", "", "export", "")),
		azExchange{body: `[{"op":"test","path":"/rev","value":3},{"op":"add","path":"/fields/System.Tags","value":"export; metronome:claimed:laptop-a"},{"op":"add","path":"/relations/-","value":{"rel":"Hyperlink","url":"https://github.com/acme/app/pull/12","attributes":{"comment":"Metronome slice I3.1"}}},{"op":"add","path":"/fields/System.State","value":"Committed"}]`, response: fixtureItem(4, "acme", "Committed", "", "export; "+claimTag, prURL)},
	)
	out, notes, err := publishRound(t, az, options, input)
	if err != nil || notes != "" || out != "claimed AB#12\nlinked AB#12 acme/app#12\nset AB#12 Committed\n" {
		t.Fatal(out, notes, err)
	}
	state, err := loadPublishState(options.StateFile)
	entry := state.Items["AB#12"]
	if err != nil || entry.State != "Committed" || entry.Assigned != "" || !slices.Equal(entry.Linked, []string{"acme/app#12"}) {
		t.Fatal(state, err)
	}
}

func TestADOPublishDropped(t *testing.T) {
	options := publishOptions(t, `{"items":{"AB#12":{"state":"Committed","assigned":"pat@example.com"}}}`)
	input := strings.ReplaceAll(doneRecord, `"done"`, `"dropped"`)
	az := fakePublishAZ(t,
		batch(fixtureItem(3, "acme", "Committed", "pat@example.com", "export; "+claimTag+"; metronome:claimed:laptop-b", "")),
		azExchange{body: `[{"op":"test","path":"/rev","value":3},{"op":"add","path":"/fields/System.Tags","value":"export; metronome:claimed:laptop-b"},{"op":"add","path":"/fields/System.AssignedTo","value":""}]`, response: fixtureItem(4, "acme", "Committed", "", "export; metronome:claimed:laptop-b", "")},
	)
	out, notes, err := publishRound(t, az, options, strings.Replace(input, `"item_id"`, `"slice_id":"I1.1","item_id"`, 1)+input)
	if err != nil || notes != "" || out != "released AB#12\n" {
		t.Fatal(out, notes, err)
	}
	state, err := loadPublishState(options.StateFile)
	if err != nil || state.Seq != 3 || len(state.Completed) != 2 || len(state.Items) != 0 {
		t.Fatal(state, err)
	}
}

func TestADOPublishSliceDrop(t *testing.T) {
	options := publishOptions(t, `{"items":{"AB#12":{"state":"Committed","assigned":"pat@example.com","adopted_seq":1,"linked":["acme/app#7"]}}}`)
	options.Mapping["dropped"] = "Removed"
	options.Mapping["slice_dropped"] = "Removed"
	before, err := loadPublishState(options.StateFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"dropped", "slice_dropped"} {
		input := fmt.Sprintf(`{"seq":3,"adopted_seq":5,"item_id":"I1","slice_id":"I1.1","ref":"AB#12","transition":%q,"pr":{"repo":"acme/app","number":7}}`, kind)
		out, notes, err := publishRound(t, fakePublishAZ(t), options, input+"\n"+input)
		if err != nil || out != "" || notes != "" {
			t.Fatal(out, notes, err)
		}
	}
	got, err := loadPublishState(options.StateFile)
	if err != nil || got.Seq != 3 || len(got.Completed) != 2 || !reflect.DeepEqual(got.Items, before.Items) {
		t.Fatal(got, err)
	}
}

func TestADOPublishInvalidPR(t *testing.T) {
	options := publishOptions(t, "null")
	input := strings.ReplaceAll(prRecord, `"pr_open"`, `"claimed"`)
	input = strings.ReplaceAll(input, `"acme/app"`, `"invalid"`)
	az := fakePublishAZ(t,
		batch(fixtureItem(3, "acme", "New", "", "export", "")),
		azExchange{body: claimPatch, response: fixtureItem(4, "acme", "Committed", "pat@example.com", "export; "+claimTag, "")},
	)
	out, notes, err := publishRound(t, az, options, input)
	if err != nil || notes != "AB#12: invalid PR reference; skipped link\n" || out != "claimed AB#12\nassigned AB#12 pat@example.com\nset AB#12 Committed\n" {
		t.Fatal(out, notes, err)
	}
	state, err := loadPublishState(options.StateFile)
	entry := state.Items["AB#12"]
	if err != nil || entry.Assigned != "pat@example.com" || entry.State != "Committed" || len(entry.Linked) != 0 {
		t.Fatal(state, err)
	}
}

func TestADOPublishClaimMapping(t *testing.T) {
	for _, test := range []struct{ name, claimed, done string }{{"scrum", "Committed", "Done"}, {"agile", "Active", "Closed"}, {"cmmi", "Active", "Closed"}, {"basic", "Doing", "Done"}} {
		mapping, ok := ProcessMapping(test.name)
		if !ok || mapping["claimed"] != test.claimed || mapping["adopted"] != test.claimed || mapping["done"] != test.done || len(mapping) != 3 {
			t.Fatal(mapping)
		}
	}
	if _, ok := ProcessMapping("waterfall"); ok {
		t.Fatal("unknown process")
	}
	options := publishOptions(t, "null")
	options.Mapping, _ = ProcessMapping("agile")
	az := fakePublishAZ(t, batch(fixtureItem(3, "acme", "New", "rev@example.com", "export", "")), azExchange{body: `[{"op":"test","path":"/rev","value":3},{"op":"add","path":"/fields/System.Tags","value":"export; metronome:claimed:laptop-a"},{"op":"add","path":"/fields/System.State","value":"Active"}]`, response: fixtureItem(4, "acme", "Active", "rev@example.com", "export; "+claimTag, "")}, azExchange{body: `[{"op":"test","path":"/rev","value":4},{"op":"add","path":"/fields/System.State","value":"Closed"},{"op":"add","path":"/fields/System.Tags","value":"export"}]`, response: fixtureItem(5, "acme", "Closed", "rev@example.com", "export", "")})
	_, notes, err := publishRound(t, az, options, claimRecord+doneRecord)
	if err != nil || !strings.Contains(notes, "assigned to rev@example.com; left alone") {
		t.Fatal(notes, err)
	}
}

func TestADOPublishOverrides(t *testing.T) {
	options := publishOptions(t, "null")
	options.Mapping["claimed"] = ""
	options.Mapping["done"] = "Removed"
	az := fakePublishAZ(t, batch(fixtureItem(3, "acme", "New", "", "export", "")), azExchange{body: `[{"op":"test","path":"/rev","value":3},{"op":"add","path":"/fields/System.Tags","value":"export; metronome:claimed:laptop-a"},{"op":"add","path":"/fields/System.AssignedTo","value":"pat@example.com"}]`, response: fixtureItem(4, "acme", "New", "pat@example.com", "export; "+claimTag, "")}, azExchange{body: `[{"op":"test","path":"/rev","value":4},{"op":"add","path":"/fields/System.State","value":"Removed"},{"op":"add","path":"/fields/System.Tags","value":"export"},{"op":"add","path":"/fields/System.AssignedTo","value":""}]`, response: fixtureItem(5, "acme", "Removed", "", "export", "")})
	if _, _, err := publishRound(t, az, options, claimRecord+doneRecord); err != nil {
		t.Fatal(err)
	}
}

func TestADOPublishSkipsAndFailures(t *testing.T) {
	for _, ref := range []string{"acme/app#7", "MET-18", "AB#0", "ab#12"} {
		_, notes, err := publishRound(t, fakePublishAZ(t), publishOptions(t, "null"), strings.ReplaceAll(claimRecord, "AB#12", ref))
		if err != nil || !strings.Contains(notes, "skipped") {
			t.Fatal(notes, err)
		}
	}
	_, notes, err := publishRound(t, fakePublishAZ(t, batch(fixtureItem(3, "other", "New", "", "export", ""))), publishOptions(t, "null"), claimRecord)
	if err != nil || !strings.Contains(notes, "selected project") {
		t.Fatal(notes, err)
	}
	for _, input := range []string{claimRecord + "{", strings.ReplaceAll(claimRecord, `"seq":1`, `"seq":0`)} {
		if _, _, err := publishRound(t, fakePublishAZ(t), publishOptions(t, "null"), input); err == nil {
			t.Fatal("accepted invalid input")
		}
	}
	for _, fail := range []azExchange{{body: linkPatch, fail: true}, {body: linkPatch, response: "{}"}} {
		options := publishOptions(t, "null")
		az := fakePublishAZ(t, batch(fixtureItem(3, "acme", "New", "", "export", "")), azExchange{body: claimPatch, response: fixtureItem(4, "acme", "Committed", "pat@example.com", "export; "+claimTag, "")}, fail)
		_, _, err := publishRound(t, az, options, claimRecord+prRecord)
		if err == nil || strings.Contains(err.Error(), "pat-token-example") || !strings.Contains(err.Error(), "AB#") {
			t.Fatal(err)
		}
		state, err := loadPublishState(options.StateFile)
		if err != nil || state.Seq != 1 || state.Items["AB#12"].Assigned != "pat@example.com" {
			t.Fatal(state, err)
		}
	}
	options := publishOptions(t, "null")
	options.StateFile = ""
	failure := batch("")
	failure.fail = true
	_, notes, err = publishRound(t, fakePublishAZ(t, failure), options, claimRecord)
	if err == nil || strings.Contains(err.Error(), "pat-token-example") || !strings.Contains(notes, "not persisted") {
		t.Fatal(notes, err)
	}
}

func TestADOParentPatchConflictRetriesRound(t *testing.T) {
	for _, status := range []int{409, 412} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			options := publishOptions(t, `{"items":{}}`)
			options.Mapping["claimed"] = "Invalid"
			reads, metadata, patches := 0, 0, 0
			az := AZ{Run: func(_ context.Context, args ...string) ([]byte, error) {
				switch args[7] {
				case "workitemtypes":
					metadata++
					return []byte(featureMetadata), nil
				case "workitemsbatch":
					reads++
					return []byte(`{"count":1,"value":[` + typedFixtureItem(12, reads+2, "New", "export", "Feature") + `]}`), nil
				case "workitems":
					patches++
					data, err := os.ReadFile(args[slices.Index(args, "--in-file")+1])
					if err != nil {
						t.Fatal(err)
					}
					var ops []patchOp
					if err := json.Unmarshal(data, &ops); err != nil {
						t.Fatal(err)
					}
					if len(ops) != 4 || ops[0].Path != "/rev" || ops[0].Value != float64(reads+2) || ops[3].Path != "/fields/System.State" || ops[3].Value != "Invalid" {
						t.Fatal("missing original State or fresh revision", string(data))
					}
					if patches == 1 {
						return nil, &exec.ExitError{Stderr: []byte(fmt.Sprintf("HTTP %d stderr-sentinel", status))}
					}
					return []byte(fixtureItem(reads+3, "acme", "Invalid", options.Assignee, "export; "+claimTag, "")), nil
				default:
					t.Fatal("unexpected probe", args)
					return nil, nil
				}
			}}
			out, notes, err := publishRound(t, az, options, claimRecord)
			state, loadErr := loadPublishState(options.StateFile)
			if err == nil || !strings.Contains(err.Error(), "the round will be retried") || strings.Contains(err.Error(), "sentinel") || loadErr != nil || reads != 1 || metadata != 0 || patches != 1 || state.Seq != 0 || len(state.Items) != 0 || len(state.Completed) != 0 || out != "" || notes != "" {
				t.Fatal(err, loadErr, reads, metadata, patches, state, out, notes)
			}
			out, notes, err = publishRound(t, az, options, claimRecord)
			state, loadErr = loadPublishState(options.StateFile)
			if err != nil || loadErr != nil || reads != 2 || metadata != 0 || patches != 2 || !state.completed(flow.Transition{Seq: 1, ItemID: "I3", SliceID: "I3.1", Transition: "claimed"}) || state.Items["AB#12"].State != "Invalid" || !strings.Contains(out, "set AB#12 Invalid") || notes != "" {
				t.Fatal(err, loadErr, reads, metadata, patches, state, out, notes)
			}
		})
	}
}
