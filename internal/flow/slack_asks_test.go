package flow_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

type askReceiptStore struct {
	flow.Store
	mode           string
	blockLoad      bool
	receiptAppends int
}

var errSlackReceiptRead = errors.New("receipt store is temporarily unreadable")

func (st *askReceiptStore) Load(ctx context.Context) ([]flow.Event, error) {
	if st.blockLoad {
		return nil, errSlackReceiptRead
	}
	return st.Store.Load(ctx)
}

func (st *askReceiptStore) Append(ctx context.Context, events []flow.Event) ([]flow.Event, error) {
	if len(events) != 1 || (events[0].Type != flow.EvSlackAskMessage && events[0].Type != flow.EvSlackDigestSent) {
		return st.Store.Append(ctx, events)
	}
	st.receiptAppends++
	switch st.mode {
	case "duplicate":
		return nil, store.ErrDuplicateID
	case "empty":
		return nil, nil
	case "wrong sequence", "wrong time", "wrong actor", "wrong type", "wrong ID", "wrong payload", "unexpected auth":
		stored, err := st.Store.Load(ctx)
		if err != nil {
			return nil, err
		}
		wrong := events[0]
		wrong.Seq = stored[len(stored)-1].Seq + 1
		switch st.mode {
		case "wrong sequence":
			wrong.Seq++
		case "wrong time":
			wrong.At = wrong.At.Add(time.Nanosecond)
		case "wrong actor":
			wrong.Actor = "somebody-else"
		case "wrong type":
			wrong.Type = flow.EvPersonSettingSet
		case "wrong ID":
			wrong.ID += "-different"
		case "wrong payload":
			wrong.Data = []byte(`{"flag_id":"F2"}`)
		case "unexpected auth":
			wrong.Auth = &flow.EventAuth{}
		}
		return []flow.Event{wrong}, nil
	case "conflicting tail":
		wrong := events[0]
		wrong.Actor = "somebody-else"
		if _, err := st.Store.Append(ctx, []flow.Event{wrong}); err != nil {
			return nil, err
		}
	case "lost acknowledgement", "lost acknowledgement and read":
		if _, err := st.Store.Append(ctx, events); err != nil {
			return nil, err
		}
		st.blockLoad = st.mode == "lost acknowledgement and read"
	case "":
		return st.Store.Append(ctx, events)
	}
	return nil, errors.New("append did not acknowledge the result")
}

func TestSlackAskReceiptAcknowledgement(t *testing.T) {
	for _, mode := range []string{"append failed", "duplicate", "empty", "wrong sequence", "wrong time", "wrong actor", "wrong type", "wrong ID", "wrong payload",
		"unexpected auth", "conflicting tail", "lost acknowledgement", "lost acknowledgement and read"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			storage, err := store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "events.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer storage.Close()
			wrapped := &askReceiptStore{Store: storage, mode: mode}
			eng, err := flow.NewEngine(ctx, flow.DefaultConfig(), wrapped, nil)
			if err != nil {
				t.Fatal(err)
			}
			h := &harness{t: t, eng: eng}
			h.backlog(1)
			raised := h.ok(eng.RaiseFlag(ctx, "pat", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Question", ""))
			span := eng.SlackAsks()[0].SlackAskSpan
			if span.OwnedSeq != raised.Events[0].Seq {
				t.Fatalf("bad ownership sequence: %+v", span)
			}
			msg := flow.SlackAskMessage{SlackAskSpan: span, Op: flow.SlackAskPost, SlackAskCoordinates: flow.SlackAskCoordinates{Team: "T1", Channel: "D1", TS: "1.1"}}
			if want := fmt.Sprintf("slack-ask:F1:pat:%d:post", span.OwnedSeq); msg.RequestID() != want {
				t.Fatalf("receipt request ID = %q, want %q", msg.RequestID(), want)
			}
			changed := eng.Changed()
			before := eng.LastSeq()
			result, err := eng.RecordSlackAskMessage(ctx, msg)
			if mode == "lost acknowledgement" {
				if err != nil || !result.Duplicate || len(result.Events) != 1 || result.Events[0].ID != msg.RequestID()+"/0" {
					t.Fatalf("lost acknowledgement was not reconciled: %+v, %v", result, err)
				}
				select {
				case <-changed:
				default:
					t.Fatal("recovered append did not notify watchers")
				}
			} else if err == nil || eng.Seen(msg.RequestID()) || eng.LastSeq() != before {
				t.Fatalf("unproven receipt acknowledged: %+v, %v", result, err)
			}
			if mode == "conflicting tail" || mode == "lost acknowledgement and read" {
				if _, err := eng.SetOwner(ctx, "pat", "owner-change", "I1", "sam"); err == nil || eng.Seen("owner-change") || eng.LastSeq() != before {
					t.Fatal("normal command bypassed unresolved receipt reconciliation", err)
				}
			}
			wrapped.mode = ""
			wrapped.blockLoad = false
			if mode == "conflicting tail" {
				if _, err := eng.RecordSlackAskMessage(ctx, msg); err == nil {
					t.Fatal("trusted an unexpected event tail on retry")
				}
				return
			}
			if mode == "lost acknowledgement and read" {
				move := h.ok(eng.SetOwner(ctx, "pat", "owner-change", "I1", "sam"))
				if len(move.Events) != 1 || move.Events[0].Seq != before+2 || !eng.Seen(msg.RequestID()) {
					t.Fatalf("normal command did not first project the recovered receipt: %+v", move)
				}
			}
			retry := h.ok(eng.RecordSlackAskMessage(ctx, msg))
			if len(retry.Events) != 1 || retry.Events[0].Seq != before+1 || retry.Events[0].Auth != nil {
				t.Fatalf("unexpected receipt projection: %+v", retry)
			}
			if mode == "lost acknowledgement" || mode == "lost acknowledgement and read" {
				if !retry.Duplicate || wrapped.receiptAppends != 1 {
					t.Fatal("recovery did not reuse the previously committed receipt")
				}
			}
			replayed, err := flow.NewEngine(ctx, flow.DefaultConfig(), storage, nil)
			if err != nil {
				t.Fatal(err)
			}
			if view, ok := replayed.SlackAsk(span); !ok || view.Post != msg.SlackAskCoordinates {
				t.Fatalf("receipt lost at restart: %+v", view)
			}
			result = h.ok(replayed.RecordSlackAskMessage(ctx, msg))
			if !result.Duplicate {
				t.Fatal("exact receipt replay did not return Duplicate")
			}
			msg.TS = "2.2"
			_, err = replayed.RecordSlackAskMessage(ctx, msg)
			wantCode(t, err, flow.CodeConflict)
		})
	}
}

func TestSlackAskOwnerSpansKeepFirstMoveAfterClose(t *testing.T) {
	h := newHarness(t, nil)
	h.backlog(1)
	ctx := t.Context()
	h.ok(h.eng.RaiseFlag(ctx, "pat", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Question", ""))
	first := h.eng.SlackAsks()[0]
	h.ok(h.eng.SetOwner(ctx, "pat", "", "I1", "pat"))
	if spans := h.eng.SlackAsks(); len(spans) != 1 || !spans[0].Equal(first) {
		t.Fatal("a no-op owner change started a new span")
	}
	move := h.ok(h.eng.SetOwner(ctx, "pat", "", "I1", "sam"))
	second := h.eng.SlackAsks()[0]
	if second.Person != "sam" || second.OwnedSeq != move.Events[0].Seq {
		t.Fatalf("wrong second span: %+v", second)
	}
	h.ok(h.eng.RecordSlackAskMessage(ctx, flow.SlackAskMessage{SlackAskSpan: first.SlackAskSpan, Op: flow.SlackAskPost,
		SlackAskCoordinates: flow.SlackAskCoordinates{Team: "T1", Channel: "D1", TS: "1.1"}}))
	h.ok(h.eng.ResolveFlag(ctx, "sam", "", first.FlagID, "private answer"))
	if asks := h.reload().SlackAsks(); len(asks) != 1 || asks[0].Op != flow.SlackAskMove || asks[0].NextOwner != "sam" || asks[0].Question != "" {
		t.Fatalf("a later close replaced the historical move: %+v", asks)
	}
}
