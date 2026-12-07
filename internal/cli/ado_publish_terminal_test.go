package cli

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestADOMirrorTerminalCleanupAcrossProcesses(t *testing.T) {
	for _, transition := range []string{"done", "dropped"} {
		t.Run(transition, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "publisher.json")
			if err := os.WriteFile(path, []byte(`{"items":{}}`), 0600); err != nil {
				t.Fatal(err)
			}
			publish := func(mode string, records ...flow.Transition) map[string]json.RawMessage {
				t.Helper()
				var input strings.Builder
				for _, r := range records {
					data, err := json.Marshal(r)
					if err != nil {
						t.Fatal(err)
					}
					input.Write(data)
					input.WriteByte('\n')
				}
				cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestADOMirrorHealthProcess$")
				cmd.Env = append(os.Environ(), "METRONOME_PUBLISHER_STATE="+path, "METRONOME_TEST_ADO_HEALTH="+mode)
				cmd.Stdin = strings.NewReader(input.String())
				if output, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("publisher: %v: %s", err, output)
				}
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				var state map[string]json.RawMessage
				if err := json.Unmarshal(data, &state); err != nil {
					t.Fatal(err)
				}
				return state
			}
			created := flow.Transition{Seq: 101, ItemID: "I3", Ref: "AB#12", SliceID: "I3.1", PlanGen: 1, SliceCreatedSeq: 101, SliceTitle: "Child", Transition: flow.TransitionSliceCreated}
			state := publish("opaque_create", created)
			if _, ok := state["ambiguous"]; !ok {
				t.Fatal("fixture has no uncertain create", state)
			}
			done := flow.Transition{Seq: 102, ItemID: created.ItemID, Ref: created.Ref, Transition: transition}
			state = publish("opaque_create", done)
			for _, key := range []string{"slices", "pending", "ambiguous"} {
				if _, ok := state[key]; ok {
					t.Fatalf("terminal item retained %s: %s", key, state[key])
				}
			}
			if !strings.Contains(string(state["metronome_health"]), "completion_unresolved") {
				t.Fatal(state)
			}
			if string(state["seq"]) != "102" {
				t.Fatal("completion progress lost", state)
			}
			// The preflight fixture fails on any az invocation. Both a fresh idle
			// process and retained-state replay must leave the terminal item alone.
			publish("preflight")
			publish("preflight", created, done)
		})
	}
}
