package flow

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"slices"
	"testing"
	"time"
)

func replayAccessFixture(t *testing.T) (*State, []Event) {
	t.Helper()
	file, err := os.Open("testdata/pre_access_request.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	state := NewState()
	var events []Event
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		var event Event
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			t.Fatal(err)
		}
		if accessEvent(event.Type) {
			t.Fatalf("fixture must predate access requests: %s", event.Type)
		}
		if err := state.Apply(event); err != nil {
			t.Fatal(err)
		}
		events = append(events, event)
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return state, events
}

func TestPreAccessRequestLogReplaysUnchanged(t *testing.T) {
	state, events := replayAccessFixture(t)
	got, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("testdata/pre_access_request.golden.json")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(append(got, '\n'), want) {
		t.Fatalf("old log replayed to a different state:\n%s", got)
	}
	if collaborators := state.ActiveCollaborators(DefaultConfig(), "example"); !slices.Equal(collaborators, []string{"lee"}) {
		t.Fatalf("collaborators = %v", collaborators)
	}
	if len(state.accessRequests) != 0 {
		t.Fatal("old log produced access requests")
	}

	at := events[len(events)-1].At.Add(time.Minute)
	appended := []Event{
		{Seq: int64(len(events) + 1), ID: "new/0", Type: EvAccessRequested, At: at, Actor: "reader",
			Data: json.RawMessage(`{"access_id":"A1","workstream":"example","requester":"reader","addressees":["pat"]}`)},
		{Seq: int64(len(events) + 2), ID: "new/1", Type: EvAccessApproved, At: at, Actor: "pat",
			Data: json.RawMessage(`{"access_id":"A1","workstream":"example","requester":"reader"}`)},
		{Seq: int64(len(events) + 3), ID: "new/2", Type: EvCollaboratorAdded, At: at, Actor: "pat",
			Data: json.RawMessage(`{"workstream":"example","actor":"reader"}`)},
	}
	for _, event := range appended {
		if !KnownEventType(event.Type) {
			t.Fatalf("replay does not know %s", event.Type)
		}
		if err := state.Apply(event); err != nil {
			t.Fatal(err)
		}
	}
	if request := state.AccessRequest("A1"); request == nil || request.Status != AccessApproved || request.DecidedBy != "pat" {
		t.Fatalf("request = %+v", request)
	}
	if collaborators := state.ActiveCollaborators(DefaultConfig(), "example"); !slices.Equal(collaborators, []string{"lee", "reader"}) {
		t.Fatalf("collaborators = %v", collaborators)
	}
	after, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(after, []byte("access")) {
		t.Fatal("access requests leaked into the serialised state")
	}
}
