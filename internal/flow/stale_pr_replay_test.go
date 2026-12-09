package flow

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"testing"
	"time"
)

func TestPreStalePRFilterLogReplaysUnchanged(t *testing.T) {
	file, err := os.Open("testdata/pre_stale_pr_filter_legacy.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	state := NewState()
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		var event Event
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			t.Fatal(err)
		}
		if event.Type == EvRunClosed {
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(event.Data, &fields); err != nil {
				t.Fatal(err)
			}
			if _, ok := fields["head_sha"]; ok {
				t.Fatalf("fixture run_closed is not the old shape: %s", event.Data)
			}
		}
		if err := state.Apply(event); err != nil {
			t.Fatal(err)
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	got, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("testdata/pre_stale_pr_filter_legacy.golden.json")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(append(got, '\n'), want) {
		t.Fatalf("old log replayed to a different state:\n%s", got)
	}
	sl := state.Slices["I1.1"]
	claimed := time.Date(2026, 11, 26, 9, 0, 0, 0, time.UTC)
	if sl.Status != SliceMerged || sl.PR == nil || sl.PR.Number != 7 || !sl.PR.MergedAt.Equal(claimed.Add(-30*24*time.Hour)) {
		t.Fatalf("recorded merge before the claim was not replayed: %+v", sl.PR)
	}
	if !sl.PR.ApprovedAt.Equal(claimed.Add(3 * time.Minute)) {
		t.Fatalf("legacy approval lost its event timestamp: %s", sl.PR.ApprovedAt)
	}
	if sl.SubmittedHead != "" || !sl.ClaimedAt().Equal(claimed) {
		t.Fatalf("old submit replayed with head %q, claimed %s", sl.SubmittedHead, sl.ClaimedAt())
	}
}
