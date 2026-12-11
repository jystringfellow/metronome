package flow

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"testing"
)

func TestPreSkillRefLogReplaysUnchanged(t *testing.T) {
	file, err := os.Open("testdata/pre_skill_ref_binding.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	state := NewState()
	scanner := bufio.NewScanner(file)
	var events []Event
	for scanner.Scan() {
		var event Event
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(event.Data, []byte("by_reference")) {
			t.Fatalf("fixture event is not the old shape: %s", event.Data)
		}
		if err := state.Apply(event); err != nil {
			t.Fatal(err)
		}
		events = append(events, event)
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	got, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("testdata/pre_skill_ref_binding.golden.json")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(append(got, '\n'), want) {
		t.Fatalf("old log replayed to a different state:\n%s", got)
	}
	if len(state.SkillsByReference) != 0 {
		t.Fatalf("old registry events replayed as reference registrations: %v", state.SkillsByReference)
	}
	if d := state.Workstreams["default"].Dispatchers["build"]; d == nil || d.SkillPin.Name != "review" {
		t.Fatalf("old dispatcher binding lost: %+v", d)
	}
	if _, ok := state.Skills["review"]; ok {
		t.Fatal("old removal not replayed")
	}
}
