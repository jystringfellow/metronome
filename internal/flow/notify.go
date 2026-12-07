package flow

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"
)

const NotifyRecordBudget = 768 << 10

type WaitPair struct {
	ID      string    `json:"id"`
	Wait    string    `json:"wait"`
	Kind    string    `json:"kind"`
	Person  string    `json:"person"`
	Since   time.Time `json:"since"`
	ItemID  string    `json:"item_id"`
	Ref     string    `json:"ref,omitempty"`
	SliceID string    `json:"slice_id,omitempty"`
	FlagID  string    `json:"flag_id,omitempty"`
	Ask     AskType   `json:"ask,omitempty"`
}

type NotifiedPair struct {
	Wait   string `json:"wait"`
	Person string `json:"person"`
}

type waitsNotified struct {
	Waits []NotifiedPair `json:"waits"`
}

func notifyPairKey(wait, person string) string { return wait + "\x00" + person }

func WaitPairID(wait, person string) string {
	return fmt.Sprintf("n-%x", sha256.Sum256([]byte(notifyPairKey(wait, person))))
}

func reviewWaitKey(sliceID string, seq int64) string {
	return "review:" + sliceID + "@" + strconv.FormatInt(seq, 10)
}

func (s *State) startReviewWait(sl *Slice, event Event) {
	if sl.Status != SliceInReview {
		s.inReviewSeq[sl.ID], s.inReviewAt[sl.ID] = event.Seq, event.At
		s.waitWorkstream[reviewWaitKey(sl.ID, event.Seq)] = sl.Workstream
	}
}

func (s *State) waitSubject(subject Subject) (string, *Item) {
	switch subject.Kind {
	case SubjectItem:
		if it := s.Items[subject.ID]; it != nil {
			return it.Workstream, it
		}
	case SubjectSlice:
		if sl := s.Slices[subject.ID]; sl != nil {
			return sl.Workstream, s.Items[sl.ItemID]
		}
	}
	return "", nil
}

func (s *State) Waits(ws string) []WaitPair {
	waits := []WaitPair{}
	add := func(pair WaitPair) {
		if _, recorded := s.notified[notifyPairKey(pair.Wait, pair.Person)]; pair.Person != "" && !recorded {
			pair.ID = WaitPairID(pair.Wait, pair.Person)
			waits = append(waits, pair)
		}
	}
	for _, flag := range s.Flags {
		if flag.Closed || flag.Owner == "" {
			continue
		}
		stream, item := s.waitSubject(flag.Subject)
		if stream != ws || item == nil {
			continue
		}
		pair := WaitPair{Wait: "ask:" + flag.ID, Kind: "ask", Person: flag.Owner, Since: flag.RaisedAt, ItemID: item.ID, Ref: item.Ref, FlagID: flag.ID, Ask: flag.Ask}
		if flag.Subject.Kind == SubjectSlice {
			pair.SliceID = flag.Subject.ID
		}
		add(pair)
	}
	for _, sl := range s.Slices {
		if sl.Workstream != ws || sl.Status != SliceInReview {
			continue
		}
		item := s.Items[sl.ItemID]
		pair := WaitPair{Wait: reviewWaitKey(sl.ID, s.inReviewSeq[sl.ID]), Kind: "review", Since: s.inReviewAt[sl.ID], ItemID: sl.ItemID, SliceID: sl.ID}
		if item != nil {
			pair.Ref = item.Ref
		}
		seen := map[string]bool{}
		for _, person := range sl.Approvers {
			if person != "" && !seen[person] {
				seen[person] = true
				pair.Person = person
				add(pair)
			}
		}
		if len(seen) == 0 && item != nil {
			pair.Person = item.Approver
			if pair.Person == "" {
				pair.Person = item.Owner
			}
			add(pair)
		}
	}
	sort.Slice(waits, func(left, right int) bool {
		first, second := waits[left], waits[right]
		if !first.Since.Equal(second.Since) {
			return first.Since.Before(second.Since)
		}
		if first.Wait != second.Wait {
			return first.Wait < second.Wait
		}
		return first.Person < second.Person
	})
	return waits
}

func (s *State) NotifyBatch(ws string, carry []string, limit int) []WaitPair {
	waits := s.Waits(ws)
	byID := make(map[string]WaitPair, len(waits))
	for _, pair := range waits {
		byID[pair.ID] = pair
	}
	batch := []WaitPair{}
	const maxPairBytes = NotifyRecordBudget - len(`{"waits":[]}`)
	budget := maxPairBytes
	add := func(pair WaitPair) bool {
		if _, ok := byID[pair.ID]; !ok {
			return true
		}
		delete(byID, pair.ID)
		if !ValidIdentity(pair.Person) || !validWaitKey(pair.Wait) {
			return true
		}
		encoded, _ := json.Marshal(NotifiedPair{Wait: pair.Wait, Person: pair.Person})
		size := len(encoded) + 1
		if size > maxPairBytes {
			return true
		}
		if len(batch) >= limit || size > budget {
			return false
		}
		batch = append(batch, pair)
		budget -= size
		return true
	}
	for _, id := range carry {
		if !add(byID[id]) {
			return batch
		}
	}
	for _, pair := range waits {
		if !add(pair) {
			break
		}
	}
	return batch
}

func (e *Engine) NotifyBatch(ws string, carry []string, limit int) ([]WaitPair, error) {
	if limit < 1 || limit > 1000 || len(carry) > 1000 {
		return nil, &Error{Code: CodeInvalid, Message: "batch limit must be 1 to 1000 with at most 1000 carry ids"}
	}
	var batch []WaitPair
	e.View(func(s *State) {
		if s.Workstreams[ws] != nil {
			batch = s.NotifyBatch(ws, carry, limit)
		}
	})
	if batch == nil {
		return nil, &Error{Code: CodeNotFound, Message: "unknown workstream"}
	}
	return batch, nil
}

func validWaitKey(wait string) bool {
	kind, key, ok := strings.Cut(wait, ":")
	if !ok || strings.ContainsAny(key, ":\x00") {
		return false
	}
	switch kind {
	case "ask":
		return key != "" && !strings.Contains(key, "@")
	case "review":
		id, seq, ok := strings.Cut(key, "@")
		number, err := strconv.ParseInt(seq, 10, 64)
		return ok && id != "" && err == nil && number > 0 && strconv.FormatInt(number, 10) == seq
	}
	return false
}

func (e *Engine) RecordWaitsNotified(ctx context.Context, actor, ws string, pairs []NotifiedPair) (Result, error) {
	return e.execute(ctx, actor, "", func(d *decider) error {
		if d.s.Workstreams[ws] == nil {
			return &Error{Code: CodeNotFound, Message: "unknown workstream"}
		}
		if len(pairs) < 1 || len(pairs) > 1000 {
			return &Error{Code: CodeInvalid, Message: "record requires 1 to 1000 wait pairs"}
		}
		var event waitsNotified
		seen := make(map[string]bool, len(pairs))
		for _, pair := range pairs {
			if !validWaitKey(pair.Wait) {
				return &Error{Code: CodeInvalid, Message: "invalid wait key"}
			}
			if d.s.waitWorkstream[pair.Wait] != ws {
				return &Error{Code: CodeInvalid, Message: "wait is not in this workstream"}
			}
			if pair.Person == "" || !ValidIdentity(pair.Person) {
				return &Error{Code: CodeInvalid, Message: "invalid wait person"}
			}
			key := notifyPairKey(pair.Wait, pair.Person)
			if _, recorded := d.s.notified[key]; !recorded && !seen[key] {
				seen[key] = true
				event.Waits = append(event.Waits, pair)
			}
		}
		if len(event.Waits) != 0 {
			d.emit(EvWaitsNotified, event)
		}
		return nil
	})
}

func (s *State) applyWaitsNotified(event Event) error {
	var payload waitsNotified
	decoder := json.NewDecoder(bytes.NewReader(event.Data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&payload); err != nil {
		return err
	}
	if decoder.Decode(new(any)) != io.EOF || len(payload.Waits) == 0 {
		return fmt.Errorf("invalid waits_notified payload")
	}
	for _, pair := range payload.Waits {
		s.notified[notifyPairKey(pair.Wait, pair.Person)] = event.At
	}
	return nil
}
