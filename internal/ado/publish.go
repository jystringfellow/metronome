package ado

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
)

type PublishOptions struct {
	Org, Project, Instance, Assignee, StateFile string
	Mapping                                     map[string]string
	TypeMapping                                 map[string]map[string]string
	TakeAssigned                                []string
	SliceType, BoardURL, RoundID, Config        string
	ConfigSet, SliceSinceSet, ServerCutover     bool
	SliceSince                                  int64
	MaxChildrenPerItem                          int
	AdoptedAway                                 map[string]int64
	Retry                                       *RetryPolicy
	Now                                         func() time.Time
}

type RetryPolicy struct {
	Create, Update, Retire, Lookup int
	CreateMinAge                   time.Duration
}

var DefaultRetryPolicy = RetryPolicy{Create: 5, Update: 10, Retire: 5, Lookup: 10, CreateMinAge: 24 * time.Hour}

func (p RetryPolicy) Valid() bool {
	return p.Create > 0 && p.Update > 0 && p.Retire > 0 && p.Lookup > 0 && p.CreateMinAge >= 0
}

func (o PublishOptions) retry() RetryPolicy {
	if o.Retry != nil {
		return *o.Retry
	}
	return DefaultRetryPolicy
}

func (o PublishOptions) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

func ValidStateMapType(name string) bool {
	if name == "" || strings.TrimSpace(name) != name || strings.ContainsAny(name, ":=") || strings.ContainsFunc(name, unicode.IsControl) {
		return false
	}
	folded := strings.Map(func(value rune) rune {
		lowest := value
		for next := unicode.SimpleFold(value); next != value; next = unicode.SimpleFold(next) {
			lowest = min(lowest, next)
		}
		return unicode.ToLower(lowest)
	}, name)
	return !github.KnownTransition(folded)
}

func (options PublishOptions) targetState(itemType, transition string) string {
	if itemType != "" {
		for name, mapping := range options.TypeMapping {
			if strings.EqualFold(name, itemType) {
				return mapping[transition]
			}
		}
	}
	return options.Mapping[transition]
}

// childTargetState uses the selected map as a full replacement, including empty maps.
func (options PublishOptions) childTargetState(childType, transition string) string {
	var mapping map[string]string
	for name, typed := range options.TypeMapping {
		if strings.EqualFold(name, childType) {
			mapping = typed
			break
		}
	}
	state, present := mapping[transition]
	if transition == "slice_dropped" && !present {
		return mapping["dropped"]
	}
	if transition == "merged" && !present {
		return mapping["done"]
	}
	return state
}

var sliceIDPattern = regexp.MustCompile(`^I[1-9][0-9]*\.[1-9][0-9]*$`)

func validSliceID(id string) bool { return sliceIDPattern.MatchString(id) }

func childTitle(title string) string {
	count := 0
	for i, r := range title {
		units := 1
		if r > 0xffff {
			units = 2
		}
		if count+units > 255 {
			return title[:i]
		}
		count += units
	}
	return title
}

type workItemTypeKey struct{ project, name string }

type workItemTypes map[workItemTypeKey]workItemTypeInfo

func (az AZ) invalidState(ctx context.Context, options PublishOptions, types workItemTypes, item WorkItem, target string, stateOnly bool) bool {
	invalid, _ := az.checkInvalidState(ctx, options, types, item, target, stateOnly)
	return invalid
}

func (az AZ) checkInvalidState(ctx context.Context, options PublishOptions, types workItemTypes, item WorkItem, target string, stateOnly bool) (bool, error) {
	var info workItemTypeInfo
	for key, cached := range types {
		if strings.EqualFold(key.project, item.Project) && strings.EqualFold(key.name, item.Type) {
			info = cached
			break
		}
	}
	if len(info.States) == 0 {
		var err error
		info, err = az.workItemType(ctx, options.Org, item.Project, item.Type)
		if err != nil || ctx.Err() != nil {
			return false, err
		}
		types[workItemTypeKey{item.Project, item.Type}] = info
	}
	if !slices.ContainsFunc(info.States, func(state struct{ Name string }) bool { return strings.EqualFold(state.Name, target) }) {
		return true, nil
	}
	for from, transitions := range info.Transitions {
		if from == "" || !strings.EqualFold(from, item.State) {
			continue
		}
		for _, transition := range transitions {
			if strings.EqualFold(transition.To, target) {
				return false, nil
			}
		}
		if !stateOnly {
			return true, nil
		}
		fresh, err := az.WorkItems(ctx, options.Org, item.Project, []int{item.ID})
		return err == nil && ctx.Err() == nil && len(fresh) == 1 && fresh[0].ID == item.ID && fresh[0].Rev == item.Rev &&
			strings.EqualFold(fresh[0].Project, item.Project) && strings.EqualFold(fresh[0].State, item.State), err
	}
	return false, nil
}

type Publisher interface {
	Publish(context.Context, PublishOptions, io.Reader, io.Writer, io.Writer) error
}

func ProcessMapping(name string) (map[string]string, bool) {
	var claimed, done string
	switch name {
	case "scrum":
		claimed, done = "Committed", "Done"
	case "agile", "cmmi":
		claimed, done = "Active", "Closed"
	case "basic":
		claimed, done = "Doing", "Done"
	default:
		return nil, false
	}
	return map[string]string{"claimed": claimed, "adopted": claimed, "done": done}, true
}

type publishedItem struct {
	AdoptedSeq int64    `json:"adopted_seq,omitempty"`
	State      string   `json:"state,omitempty"`
	Baseline   string   `json:"baseline,omitempty"`
	Assigned   string   `json:"assigned,omitempty"`
	Linked     []string `json:"linked,omitempty"`
	Taken      bool     `json:"taken,omitempty"`
}

type publishState struct {
	Failure         string                   `json:"failure,omitempty"`
	SliceType       string                   `json:"slice_type,omitempty"`
	Config          string                   `json:"config,omitempty"`
	Slices          map[string]sliceWork     `json:"slices,omitempty"`
	Pending         map[string]sliceWork     `json:"pending,omitempty"`
	Ambiguous       map[string]sliceWork     `json:"ambiguous,omitempty"`
	Round           *sliceRound              `json:"round,omitempty"`
	MetronomeHealth *mirrorHealth            `json:"metronome_health,omitempty"`
	Items           map[string]publishedItem `json:"items"`
	Seq             int64                    `json:"seq,omitempty"`
	Completed       []string                 `json:"completed,omitempty"`

	mirrorFieldsPresent bool
}

func loadPublishState(path string) (publishState, error) {
	var state publishState
	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return state, err
		}
		if len(data) > flow.MaxPublisherState {
			return state, fmt.Errorf("publisher state too large")
		}
		if err := json.Unmarshal(data, &state); err != nil {
			return state, err
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(data, &fields); err != nil {
			return state, err
		}
		for _, key := range []string{"slice_type", "config", "slices", "pending", "ambiguous", "round", "metronome_health"} {
			if _, exists := fields[key]; exists {
				state.mirrorFieldsPresent = true
				break
			}
		}
	}
	if state.Items == nil {
		state.Items = map[string]publishedItem{}
	}
	return state, nil
}

func savePublishState(path string, state publishState) error {
	if path == "" {
		return nil
	}
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if len(data) > flow.MaxPublisherState {
		return fmt.Errorf("publisher state too large")
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".publish-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(data)
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(file.Name(), path)
}

var workItemRef = regexp.MustCompile(`^AB#([1-9][0-9]*)$`)

func workItemID(ref string) int {
	match := workItemRef.FindStringSubmatch(ref)
	if match == nil {
		return 0
	}
	id, err := strconv.Atoi(match[1])
	if err != nil {
		return 0
	}
	return id
}

func transitionKey(record flow.Transition) string {
	return record.ItemID + "/" + record.SliceID + "/" + record.Transition
}

func (state publishState) completed(record flow.Transition) bool {
	return record.Seq < state.Seq || record.Seq == state.Seq && slices.Contains(state.Completed, transitionKey(record))
}

func (az AZ) Publish(ctx context.Context, options PublishOptions, input io.Reader, out, notes io.Writer) error {
	state, err := loadPublishState(options.StateFile)
	if err != nil {
		return err
	}
	if options.SliceType != "" {
		return az.publishSlices(ctx, options, state, input, out, notes)
	}
	if state.mirrorFieldsPresent || state.Failure != "" || state.SliceType != "" || state.Config != "" || state.Slices != nil || state.Pending != nil || state.Ambiguous != nil || state.Round != nil || state.MetronomeHealth != nil {
		state.resetMirror()
		if err := savePublishState(options.StateFile, state); err != nil {
			return err
		}
	}
	if options.StateFile == "" {
		fmt.Fprintln(notes, "publisher state is not persisted; use metronome publish")
	}
	var records []flow.Transition
	var ids []int
	seen := map[int]bool{}
	scanner := bufio.NewScanner(input)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		var record flow.Transition
		if err := json.Unmarshal(scanner.Bytes(), &record); err != nil {
			return fmt.Errorf("transition: %w", err)
		}
		if record.Seq <= 0 || record.ItemID == "" || record.Ref == "" || record.Transition == "" {
			return fmt.Errorf("transition needs seq, item_id, ref and transition")
		}
		if !github.KnownTransition(record.Transition) || state.completed(record) {
			continue
		}
		records = append(records, record)
		if github.SliceDropTransition(record) {
			continue
		}
		if id := workItemID(record.Ref); id > 0 && !seen[id] {
			ids = append(ids, id)
			seen[id] = true
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	items, err := az.WorkItems(ctx, options.Org, options.Project, ids)
	if err != nil {
		return err
	}
	byID := map[int]WorkItem{}
	for _, item := range items {
		byID[item.ID] = item
	}
	types := workItemTypes{}
	for _, record := range records {
		if state.completed(record) {
			continue
		}
		id := workItemID(record.Ref)
		item := byID[id]
		switch {
		case github.SliceDropTransition(record):
		case id == 0:
			fmt.Fprintf(notes, "%s: not an Azure Boards work item from ado items; skipped\n", record.Ref)
		case !strings.EqualFold(item.Project, options.Project) || item.Project == "":
			fmt.Fprintf(notes, "%s: not in the selected project; skipped\n", record.Ref)
		default:
			entry := state.Items[record.Ref]
			updated, entry, err := az.publishRecord(ctx, options, types, item, entry, record, out, notes)
			if err != nil {
				return err
			}
			byID[id] = updated
			if releasing(record.Transition) {
				delete(state.Items, record.Ref)
			} else {
				state.Items[record.Ref] = entry
			}
		}
		if record.Seq > state.Seq {
			state.Seq, state.Completed = record.Seq, nil
		}
		state.Completed = append(state.Completed, transitionKey(record))
		if err := savePublishState(options.StateFile, state); err != nil {
			return err
		}
	}
	return nil
}

func includesFold(values []string, target string) bool {
	return slices.ContainsFunc(values, func(value string) bool { return strings.EqualFold(value, target) })
}

func releasing(transition string) bool { return transition == "done" || transition == "dropped" }

type patchOp struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value any    `json:"value"`
}

// preRequestKind reports az failures that provably happen before any request is sent.
func preRequestKind(kind string) bool { return kind == azLoginRequired || kind == azUnavailable }

func (az AZ) patch(ctx context.Context, options PublishOptions, item WorkItem, ops []patchOp, addedLink string) (WorkItem, error) {
	if item.Rev <= 0 {
		return item, fmt.Errorf("%s: missing work item revision", ref(item.ID))
	}
	ops = append([]patchOp{{"test", "/rev", item.Rev}}, ops...)
	data, err := az.invoke(ctx, options.Org, options.Project, "workitems", workItemRoute(item.ID), nil, "PATCH", "application/json-patch+json", ops)
	var failed *azExitError
	if errors.As(err, &failed) && failed.StatusCode == 0 && preRequestKind(failed.Kind) {
		return item, fmt.Errorf("%s: az failed before sending the update to Azure DevOps: %w", ref(item.ID), err)
	}
	// Without an HTTP status az may have failed before or after sending (a reset connection can follow an
	// applied PATCH), so only its own error is reported.
	if errors.As(err, &failed) && failed.StatusCode == 0 {
		return item, fmt.Errorf("%s: az failed without reporting an HTTP status: %w", ref(item.ID), err)
	}
	if err != nil {
		return item, fmt.Errorf("%s: az could not update the work item (it may have changed since it was read, or the state may not be valid for its type): %w", ref(item.ID), err)
	}
	var raw rawWorkItem
	if err := json.Unmarshal(data, &raw); err != nil {
		return item, fmt.Errorf("%s: invalid work item response: %w", ref(item.ID), err)
	}
	updated, err := raw.workItem()
	if err != nil {
		return item, err
	}
	if updated.ID != item.ID || updated.Rev <= item.Rev || !strings.EqualFold(updated.Project, item.Project) {
		return item, fmt.Errorf("%s: inconsistent work item response", ref(item.ID))
	}
	if raw.Relations == nil {
		updated.Links = slices.Clone(item.Links)
		updated.Hyperlinks = slices.Clone(item.Hyperlinks)
		updated.LinkedPRs = item.LinkedPRs
		updated.Parent = item.Parent
		updated.Children = slices.Clone(item.Children)
		updated.Predecessors = slices.Clone(item.Predecessors)
		updated.Relations = slices.Clone(item.Relations)
		if addedLink != "" && !includesFold(updated.Links, addedLink) {
			updated.Links = append(updated.Links, addedLink)
			link := Hyperlink{URL: addedLink}
			for _, op := range ops {
				if op.Path == "/relations/-" {
					// Decode the operation shape without requiring callers to share a concrete type.
					data, err := json.Marshal(op.Value)
					if err == nil {
						var rel struct {
							URL        string
							Attributes struct{ Comment string }
						}
						if json.Unmarshal(data, &rel) == nil && rel.URL == addedLink {
							link.Comment = rel.Attributes.Comment
						}
					}
				}
			}
			updated.Hyperlinks = append(updated.Hyperlinks, link)
		}
	}
	if updated.Type == "" {
		updated.Type = item.Type
	}
	return updated, nil
}

func (az AZ) publishRecord(ctx context.Context, options PublishOptions, types workItemTypes, item WorkItem, entry publishedItem, record flow.Transition, out, notes io.Writer) (WorkItem, publishedItem, error) {
	if record.AdoptedSeq > 0 && record.AdoptedSeq != entry.AdoptedSeq {
		entry = publishedItem{AdoptedSeq: record.AdoptedSeq}
	}
	if !entry.Taken && entry.Assigned == "" && record.Takeover != nil && includesFold(options.TakeAssigned, record.Takeover.Assignee) {
		entry.Taken = true
		if record.AdoptedSeq == 0 {
			entry.State = record.Takeover.State
			entry.Baseline = "takeover"
		}
	}
	var ops []patchOp
	var messages []string
	var addedLink string
	field := func(name, value string) { ops = append(ops, patchOp{"add", "/fields/System." + name, value}) }
	tag := claimPrefix + options.Instance
	id := record.Ref
	claiming := record.Transition == "claimed" || record.Transition == "adopted"
	if claiming {
		if !includesFold(item.Tags, tag) {
			field("Tags", strings.Join(append(slices.Clone(item.Tags), tag), "; "))
			messages = append(messages, "claimed "+id)
		}
		if !entry.Taken && record.Transition == "claimed" {
			switch {
			case entry.Assigned != "" && item.AssignedTo == "":
				fmt.Fprintf(notes, "%s is unassigned; left alone\n", id)
			case entry.Assigned != "" && !strings.EqualFold(item.AssignedTo, entry.Assigned):
				fmt.Fprintf(notes, "%s is assigned to %s; left alone\n", id, item.AssignedTo)
			case item.AssignedTo == "" && entry.Assigned == "":
				field("AssignedTo", options.Assignee)
				entry.Assigned = options.Assignee
				messages = append(messages, "assigned "+id+" "+options.Assignee)
			case !strings.EqualFold(item.AssignedTo, options.Assignee):
				fmt.Fprintf(notes, "%s is assigned to %s; left alone\n", id, item.AssignedTo)
			}
		}
	}
	if record.PR != nil && record.PR.Number > 0 {
		pr := github.FormatPRRef(record.PR.Repo, record.PR.Number)
		if repo, number, err := github.ParsePRRef(pr); err != nil {
			fmt.Fprintf(notes, "%s: invalid PR reference; skipped link\n", id)
		} else if !includesFold(entry.Linked, pr) {
			link := fmt.Sprintf("https://github.com/%s/pull/%d", repo, number)
			if !includesFold(item.Links, link) {
				ops = append(ops, patchOp{"add", "/relations/-", map[string]any{"rel": "Hyperlink", "url": link, "attributes": map[string]string{"comment": "Metronome slice " + record.SliceID}}})
				addedLink = link
				messages = append(messages, "linked "+id+" "+pr)
			}
			entry.Linked = append(entry.Linked, pr)
		}
	}
	stateBefore, baselineBefore := entry.State, entry.Baseline
	stateOp, stateMessage := -1, -1
	target := options.targetState(item.Type, record.Transition)
	if target != "" && !(entry.Taken && claiming) {
		switch {
		case entry.State != "" && !strings.EqualFold(item.State, entry.State):
			baseline := "Metronome set " + entry.State
			if entry.Taken {
				switch entry.Baseline {
				case "takeover":
					baseline = "takeover (" + entry.State + ")"
				case "metronome":
				default:
					baseline = "Metronome recorded " + entry.State
				}
			}
			fmt.Fprintf(notes, "%s: State is %s, changed since %s; left alone\n", id, item.State, baseline)
		case strings.EqualFold(item.State, target):
			entry.State = target
		default:
			stateOp, stateMessage = len(ops), len(messages)
			field("State", target)
			entry.State = target
			entry.Baseline = "metronome"
			messages = append(messages, "set "+id+" "+target)
		}
	}
	if releasing(record.Transition) || record.Transition == flow.TransitionClaimReleased {
		if includesFold(item.Tags, tag) {
			field("Tags", strings.Join(slices.DeleteFunc(slices.Clone(item.Tags), func(value string) bool { return strings.EqualFold(value, tag) }), "; "))
			messages = append(messages, "released "+id)
		}
		if entry.Assigned != "" && item.AssignedTo != "" {
			if strings.EqualFold(item.AssignedTo, entry.Assigned) {
				field("AssignedTo", "")
			} else {
				fmt.Fprintf(notes, "%s is assigned to %s; left alone\n", id, item.AssignedTo)
			}
		}
		entry.Assigned = ""
	}
	if len(ops) != 0 {
		updated, err := az.patch(ctx, options, item, ops, addedLink)
		if err != nil {
			if roundHoldCode(err) != "" {
				return item, entry, fmt.Errorf("the round will be retried: %w", err)
			}
			var exit *azExitError
			if conflictStatus(err) || stateOp < 0 || item.Type == "" || ctx.Err() != nil || !errors.As(err, &exit) ||
				!az.invalidState(ctx, options, types, item, target, len(ops) == 1) || ctx.Err() != nil {
				return item, entry, fmt.Errorf("the round will be retried: %w", err)
			}
			ops = slices.Delete(ops, stateOp, stateOp+1)
			messages = slices.Delete(messages, stateMessage, stateMessage+1)
			if len(ops) > 0 {
				updated, err = az.patch(ctx, options, item, ops, addedLink)
				if err != nil {
					return item, entry, fmt.Errorf("the round will be retried: %w", err)
				}
			}
			entry.State, entry.Baseline = stateBefore, baselineBefore
			itemType := strconv.QuoteToGraphic(item.Type)
			fmt.Fprintf(notes, "%s: invalid State %q for %s; left alone\n", id, target, itemType[1:len(itemType)-1])
		}
		item = updated
		for _, message := range messages {
			fmt.Fprintln(out, message)
		}
	}
	return item, entry, nil
}
