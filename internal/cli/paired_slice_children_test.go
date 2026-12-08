package cli_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/supervise"
)

// pairedADOHarness runs serve with a stored paired Azure DevOps source over the fake az provider.
type pairedADOHarness struct {
	t      *testing.T
	dir    string
	client api.Client
	stop   func()
	added  bool
}

const pairedADOBoardURL = "https://example.com/board"

func startPairedADO(t *testing.T, parents map[int]string) *pairedADOHarness {
	t.Helper()
	return startPairedADOBoard(t, parents, pairedADOBoardURL)
}

// startPairedADOBoard starts a paired ADO service whose config sets board_url to boardURL, or leaves it unset when
// boardURL is empty.
func startPairedADOBoard(t *testing.T, parents map[int]string, boardURL string) *pairedADOHarness {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("EXAMPLE_TEST_BIN", os.Args[0])
	t.Setenv("EXAMPLE_FIXTURES", dir)
	t.Setenv("METRONOME_TEST_HELPER", "1")
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	h := &pairedADOHarness{t: t, dir: dir}
	h.write("az", "#!/bin/sh\nexec \"$EXAMPLE_TEST_BIN\" fake-az \"$@\"\n", 0700)
	for id, kind := range parents {
		data, err := json.Marshal(fakeAzureItem{ID: id, Rev: 1, Fields: map[string]any{"System.TeamProject": "Team", "System.WorkItemType": kind, "System.State": "New", "System.Tags": "", "System.Title": "Example"}})
		if err != nil {
			t.Fatal(err)
		}
		h.write(fmt.Sprintf("azure-%d.json", id), string(data), 0600)
	}
	profile := instance.Connector{Name: "boards", Kind: "ado", Instance: "boards", Org: "https://dev.azure.com/example", Assignee: "team@example.com",
		Projects: []string{"Team"}, SliceTypes: []string{"Product Backlog Item", "Task"}, StateMap: instance.StateMap{ByType: map[string]map[string]string{
			"Feature":              {"claimed": "In Progress", "adopted": "In Progress", "done": "Done"},
			"Product Backlog Item": {"claimed": "Committed", "adopted": "Committed", "merged": "Done", "done": "Done", "dropped": "Done"},
			"Task":                 {"claimed": "In Progress", "adopted": "In Progress", "merged": "Done", "done": "Done", "dropped": "Done"},
		}}}
	workstream := map[string]any{"name": "default", "owners": []string{"owner"}, "limits": map[string]int{"ready": 20}}
	data := map[string]any{"version": 1, "actor": "operator", "operators": []string{"operator"}, "connectors": []instance.Connector{profile}, "workstreams": []any{workstream}}
	if boardURL != "" {
		data["board_url"] = boardURL
	}
	h.client, _, h.stop = startStoredLoopService(t, filepath.Join(dir, "test.db"), filepath.Join(dir, "config.json"), data, cli.Deps{Self: []string{os.Args[0], "paired-metronome"}})
	return h
}

func (h *pairedADOHarness) write(name, content string, mode os.FileMode) {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(h.dir, name), []byte(content), mode); err != nil {
		h.t.Fatal(err)
	}
}

func (h *pairedADOHarness) read(name string) string {
	data, err := os.ReadFile(filepath.Join(h.dir, name))
	if err != nil && !os.IsNotExist(err) {
		h.t.Fatal(err)
	}
	return string(data)
}

func (h *pairedADOHarness) item(id int) fakeAzureItem {
	h.t.Helper()
	var item fakeAzureItem
	if data := h.read(fmt.Sprintf("azure-%d.json", id)); data != "" {
		if err := json.Unmarshal([]byte(data), &item); err != nil {
			h.t.Fatal(err)
		}
	}
	return item
}

// relations lists an item's relations of rel by their target URLs.
func (h *pairedADOHarness) relations(id int, rel string) []string {
	var urls []string
	for _, raw := range h.item(id).Relations {
		relation, _ := raw.(map[string]any)
		if relation["rel"] == rel {
			urls = append(urls, relation["url"].(string))
		}
	}
	return urls
}

func (h *pairedADOHarness) setSource(params ...string) {
	h.t.Helper()
	verb := "set"
	if !h.added {
		verb, h.added = "add", true
	}
	args := []string{"source", verb, "default", "az", "--command", "boards", "--every", "80ms", "--param", "project=Team", "--param", "query=12345678-1234-1234-1234-123456789abc", "--param", "owner=owner"}
	for _, param := range params {
		args = append(args, "--param", param)
	}
	runLoopCLI(h.t, h.client, 0, args...)
}

func (h *pairedADOHarness) board() api.Board {
	h.t.Helper()
	var result api.Board
	if err := h.client.Get(h.t.Context(), "/v1/board", &result); err != nil {
		h.t.Fatal(err)
	}
	return result
}

func (h *pairedADOHarness) post(path string, body any) flow.Result {
	h.t.Helper()
	var result flow.Result
	if err := h.client.Post(h.t.Context(), path, "", body, &result); err != nil {
		h.t.Fatalf("%s: %v", path, err)
	}
	return result
}

// publisher returns the stored pair's latest cursor and state from the event log.
func (h *pairedADOHarness) publisher(name string) flow.PublisherCursor {
	h.t.Helper()
	var events []flow.Event
	if err := h.client.Get(h.t.Context(), "/v1/events", &events); err != nil {
		h.t.Fatal(err)
	}
	var cursor flow.PublisherCursor
	for _, event := range events {
		if event.Type != flow.EvPublisherAdvanced {
			continue
		}
		var payload struct {
			Publisher string `json:"publisher"`
			flow.PublisherCursor
		}
		if err := json.Unmarshal(event.Data, &payload); err != nil {
			h.t.Fatal(err)
		}
		if payload.Publisher == name {
			// An advance that leaves the state unchanged carries no state.
			cursor.Seq = payload.Seq
			if len(payload.State) > 0 {
				cursor.State = payload.State
			}
		}
	}
	return cursor
}

type publisherMirror struct {
	Slices map[string]struct {
		ID           int   `json:"id"`
		Predecessors []int `json:"predecessors"`
	} `json:"slices"`
	Health struct {
		HasPending bool   `json:"has_pending"`
		Config     string `json:"config"`
	} `json:"metronome_health"`
}

func (h *pairedADOHarness) mirror(name string) publisherMirror {
	h.t.Helper()
	var state publisherMirror
	if raw := h.publisher(name).State; len(raw) > 0 {
		if err := json.Unmarshal(raw, &state); err != nil {
			h.t.Fatal(err)
		}
	}
	return state
}

func (h *pairedADOHarness) rounds() []connectorRound {
	h.t.Helper()
	var rounds []connectorRound
	for _, line := range strings.Split(strings.TrimSpace(h.read("rounds")), "\n") {
		if line == "" {
			continue
		}
		var round connectorRound
		if err := json.Unmarshal([]byte(line), &round); err != nil {
			h.t.Fatal(err)
		}
		rounds = append(rounds, round)
	}
	return rounds
}

func (h *pairedADOHarness) publishRounds() []connectorRound {
	return slices.DeleteFunc(h.rounds(), func(round connectorRound) bool { return round.Kind != "publish" })
}

func (h *pairedADOHarness) item10() flow.Item {
	h.t.Helper()
	var found flow.Item
	waitFor(h.t, func() bool {
		for _, item := range h.board().Items {
			if item.Ref == "AB#10" && item.Status == flow.ItemReady {
				found = item
				return true
			}
		}
		return false
	})
	return found
}

// planTwoSlices plans item with two slices, the second after the first, and claims the first. It returns the run and
// the claim's last event sequence, which the publisher cursor reaches once it has read the claim.
func (h *pairedADOHarness) planTwoSlices(item flow.Item) (string, int64) {
	h.t.Helper()
	h.post("/v1/plan/start", api.PlanStartRequest{Workstream: "default", ItemID: item.ID})
	planner := h.client
	planner.Actor = "planner"
	plan := []flow.SliceSpec{{Title: "First", Repo: "acme/app"}, {Title: "Second", Repo: "acme/app", After: []int{1}}}
	if err := planner.Post(h.t.Context(), "/v1/items/"+item.ID+"/plan/propose", "", api.ProposeRequest{Slices: plan}, nil); err != nil {
		h.t.Fatal(err)
	}
	h.post("/v1/items/"+item.ID+"/plan/approve", api.ApproveRequest{})
	result := h.post("/v1/claims", api.ClaimRequest{Workstream: "default", RunnerID: "team", SliceID: item.ID + ".1"})
	var last int64
	for _, ev := range result.Events {
		last = max(last, ev.Seq)
	}
	for _, ev := range result.Events {
		if ev.Type == flow.EvSliceClaimed {
			var payload struct {
				RunID string `json:"run_id"`
			}
			if err := json.Unmarshal(ev.Data, &payload); err == nil && payload.RunID != "" {
				return payload.RunID, last
			}
		}
	}
	h.t.Fatal("claim did not emit a run")
	return "", 0
}

// publishRevision returns the revision of the stored publish loop, or 0 before it runs.
func (h *pairedADOHarness) publishRevision() int64 {
	h.t.Helper()
	for _, loop := range h.board().Loops {
		if loop.Name == "stored publish default/az" {
			return loop.Revision
		}
	}
	return 0
}

// waitHealthyAfter waits until a publish loop revision newer than revision is healthy, so events posted next reach
// the revision a setSource started rather than the one it replaced.
func (h *pairedADOHarness) waitHealthyAfter(revision int64) {
	h.t.Helper()
	waitFor(h.t, func() bool {
		return slices.ContainsFunc(h.board().Loops, func(loop supervise.LoopStatus) bool {
			return loop.Name == "stored publish default/az" && loop.Revision > revision && loop.State == "healthy"
		})
	})
}

func (h *pairedADOHarness) waitHealthy() {
	h.t.Helper()
	waitFor(h.t, func() bool {
		return slices.ContainsFunc(h.board().Loops, func(loop supervise.LoopStatus) bool {
			return loop.Name == "stored publish default/az" && loop.State == "healthy"
		})
	})
}

func TestServePairedADOSliceChildren(t *testing.T) {
	for _, tc := range []struct {
		name, parentType, sliceType, claimed, board string
	}{
		{"features get backlog item children", "Feature", "Product Backlog Item", "Committed", pairedADOBoardURL},
		{"backlog items get task children", "Product Backlog Item", "Task", "In Progress", pairedADOBoardURL},
		{"no slice_type keeps parent mirroring", "Feature", "", "", pairedADOBoardURL},
		// Without board_url the publisher gets no METRONOME_BOARD_URL at all.
		{"no board_url sets no board variable", "Feature", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := startPairedADOBoard(t, map[int]string{10: tc.parentType}, tc.board)
			if tc.sliceType != "" {
				h.setSource("slice_type=" + tc.sliceType)
			} else {
				h.setSource()
			}
			item := h.item10()
			run, _ := h.planTwoSlices(item)
			h.post("/v1/runs/"+run+"/submit", map[string]string{"branch": "example"})
			h.post("/v1/github/pr-opened", api.GitHubRequest{SliceID: item.ID + ".1", Repo: "acme/app", Number: 43, HeadSHA: "head"})
			h.post("/v1/github/merged", api.GitHubRequest{SliceID: item.ID + ".1", By: "owner"})
			const pr = "https://github.com/acme/app/pull/43"
			if tc.sliceType == "" {
				waitFor(t, func() bool { return slices.Contains(h.relations(10, "Hyperlink"), pr) })
				h.waitHealthy()
				if h.read("creates") != "" {
					t.Fatal("created children without slice_type:", h.read("creates"))
				}
				for _, round := range h.publishRounds() {
					args := strings.Join(round.Args, " ")
					if strings.Contains(args, "--slice-type") || strings.Contains(args, "--server-cutover") || !round.HasConfig || round.Config != "" || round.Board != tc.board || round.HasBoard != (tc.board != "") {
						t.Fatalf("unexpected legacy publish round: %+v", round)
					}
					if slices.ContainsFunc(round.Batch, func(record flow.Transition) bool { return record.SliceCreatedSeq != 0 || record.PlanGen != 0 }) {
						t.Fatalf("legacy publisher received slice lifecycle metadata: %+v", round.Batch)
					}
				}
				return
			}
			first, second := 101, 102
			waitFor(t, func() bool {
				child := h.item(first)
				return child.Fields["System.State"] == "Done" && slices.Contains(h.relations(first, "Hyperlink"), pr) && len(h.relations(second, "System.LinkTypes.Dependency-Reverse")) == 1
			})
			h.waitHealthy()
			for _, id := range []int{first, second} {
				child := h.item(id)
				if child.Fields["System.WorkItemType"] != tc.sliceType || !slices.Contains(h.relations(id, "System.LinkTypes.Hierarchy-Reverse"), "https://dev.azure.com/example/Team/_apis/wit/workItems/10") ||
					!slices.Contains(h.relations(id, "Hyperlink"), pairedADOBoardURL+"/items/"+item.ID) || !strings.Contains(child.Fields["System.Tags"].(string), "metronome:slice:boards:") {
					t.Fatalf("child %d: %+v", id, child)
				}
			}
			if got := h.relations(second, "System.LinkTypes.Dependency-Reverse"); !slices.Equal(got, []string{fmt.Sprintf("https://dev.azure.com/example/Team/_apis/wit/workItems/%d", first)}) {
				t.Fatal(got)
			}
			if h.item(second).Fields["System.State"] != "New" || slices.Contains(h.relations(10, "Hyperlink"), pr) {
				t.Fatalf("PR or State landed on the wrong item: %+v %+v", h.item(second), h.item(10))
			}
			// The claim moved the first child through its type's claimed State before merge.
			patches := h.read("patches")
			if !strings.Contains(patches, fmt.Sprintf(`"ID":%d`, first)) || !strings.Contains(patches, fmt.Sprintf("%q", tc.claimed)) {
				t.Fatal(patches)
			}
			// The publisher commits its state after its ADO writes, so wait for the recorded predecessor.
			waitFor(t, func() bool {
				state := h.mirror("az")
				for _, binding := range state.Slices {
					if binding.ID == second {
						return slices.Equal(binding.Predecessors, []int{first}) && !state.Health.HasPending
					}
				}
				return false
			})
			rounds := h.publishRounds()
			if len(rounds) == 0 {
				t.Fatal("no publish rounds")
			}
			for _, round := range rounds {
				args := strings.Join(round.Args, " ")
				if !strings.Contains(args, "--slice-type="+tc.sliceType) || !strings.Contains(args, "--server-cutover") || round.Board != pairedADOBoardURL ||
					!strings.HasPrefix(round.Config, "slice_type="+tc.sliceType+";since=") || round.Config == "slice_type="+tc.sliceType+";since=0" {
					t.Fatalf("unexpected mirrored publish round: %+v", round)
				}
			}
		})
	}
}

func TestServePairedADOSliceIdleHousekeeping(t *testing.T) {
	bound := func(t *testing.T) (*pairedADOHarness, flow.Item, string) {
		t.Helper()
		h := startPairedADO(t, map[int]string{10: "Feature"})
		h.setSource("slice_type=Product Backlog Item")
		item := h.item10()
		run, claimed := h.planTwoSlices(item)
		// Wait for the cursor to pass the claim too, so the source is idle before each case changes it.
		waitFor(t, func() bool {
			state := h.mirror("az")
			return len(state.Slices) == 2 && !state.Health.HasPending && h.publisher("az").Seq >= claimed
		})
		return h, item, run
	}
	childMarkers := func(h *pairedADOHarness) []string {
		var tags []string
		for _, id := range []int{101, 102} {
			tags = append(tags, h.item(id).Fields["System.Tags"].(string))
		}
		return tags
	}
	mirroredRounds := func(h *pairedADOHarness) []connectorRound {
		return slices.DeleteFunc(h.publishRounds(), func(round connectorRound) bool {
			return round.Target != "Team" || !slices.Contains(round.Args, "--slice-type=Product Backlog Item")
		})
	}
	t.Run("removing and re-enabling slice_type starts clean", func(t *testing.T) {
		h, item, run := bound(t)
		cursor, markers := h.publisher("az").Seq, childMarkers(h)
		before := h.mirror("az").Health.Config
		h.setSource()
		waitFor(t, func() bool { return len(h.mirror("az").Slices) == 0 })
		if got := h.publisher("az").Seq; got != cursor {
			t.Fatalf("removing slice_type moved the cursor: %d -> %d", cursor, got)
		}
		revision := h.publishRevision()
		h.setSource("slice_type=Product Backlog Item")
		h.waitHealthyAfter(revision)
		h.post("/v1/runs/"+run+"/submit", map[string]string{"branch": "example"})
		h.post("/v1/github/pr-opened", api.GitHubRequest{SliceID: item.ID + ".1", Repo: "acme/app", Number: 44, HeadSHA: "head"})
		waitFor(t, func() bool {
			rounds := mirroredRounds(h)
			last := rounds[len(rounds)-1]
			return strings.HasPrefix(last.Config, "slice_type=Product Backlog Item;since=") && last.Config != before &&
				slices.Contains(h.relations(10, "Hyperlink"), "https://github.com/acme/app/pull/44")
		})
		h.waitHealthy()
		// Slices from before re-enablement are pre-cutover: their children stay open with active markers, are
		// neither recreated nor retired, and their PR goes to the parent.
		if strings.Count(h.read("creates"), "\n") != 2 || len(h.mirror("az").Slices) != 0 || len(h.relations(101, "Hyperlink")) != 1 {
			t.Fatalf("re-enablement did not start clean: %+v, creates %s", h.mirror("az"), h.read("creates"))
		}
		if got := childMarkers(h); !slices.Equal(got, markers) {
			t.Fatalf("children lost their active markers: %v -> %v", markers, got)
		}
	})
	t.Run("re-enabling before an idle round clears bindings", func(t *testing.T) {
		h, _, _ := bound(t)
		cursor, markers := h.publisher("az").Seq, childMarkers(h)
		h.setSource()
		h.setSource("slice_type=Product Backlog Item")
		waitFor(t, func() bool { return len(h.mirror("az").Slices) == 0 })
		h.waitHealthy()
		if got := h.publisher("az").Seq; got != cursor || strings.Count(h.read("creates"), "\n") != 2 || !slices.Equal(childMarkers(h), markers) {
			t.Fatalf("cursor %d -> %d, creates %s, markers %v", cursor, got, h.read("creates"), childMarkers(h))
		}
	})
	t.Run("an adopted-away item prunes its bindings once", func(t *testing.T) {
		h, item, _ := bound(t)
		cursor := h.publisher("az").Seq
		runLoopCLI(t, h.client, 0, "source", "add", "default", "az2", "--command", "boards", "--every", "1h", "--param", "project=Team", "--param", "query=12345678-1234-1234-1234-123456789abd", "--param", "owner=owner")
		operator := h.client
		operator.Actor = "operator"
		runLoopCLI(t, operator, 0, "source", "adopt", "default", "az2", item.Ref)
		waitFor(t, func() bool {
			var state struct {
				Health struct {
					TrackedRefs map[string]int64 `json:"tracked_refs"`
				} `json:"metronome_health"`
				Slices map[string]any `json:"slices"`
			}
			if raw := h.publisher("az").State; len(raw) > 0 {
				_ = json.Unmarshal(raw, &state)
			}
			_, tracked := state.Health.TrackedRefs[item.Ref]
			return len(state.Slices) == 0 && !tracked
		})
		if got := h.publisher("az").Seq; got != cursor {
			t.Fatalf("pruning moved the cursor: %d -> %d", cursor, got)
		}
		h.waitHealthy()
		count := len(mirroredRounds(h))
		// Let several more idle rounds of the 80ms loop pass.
		var seen []time.Time
		waitFor(t, func() bool {
			for _, loop := range h.board().Loops {
				if loop.Name == "stored publish default/az" && !loop.LastSuccessAt.IsZero() && !slices.Contains(seen, loop.LastSuccessAt) {
					seen = append(seen, loop.LastSuccessAt)
				}
			}
			return len(seen) >= 4
		})
		if got := len(mirroredRounds(h)); got != count {
			t.Fatalf("idle housekeeping re-ran after pruning: %d -> %d rounds", count, got)
		}
	})
}
