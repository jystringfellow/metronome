package flow_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestSlackDigestSchedule(t *testing.T) {
	h := newHarness(t, func(cfg *flow.Config) { cfg.AskTimeout = 30 * time.Minute })
	ctx := flow.WithAuth(t.Context(), "https://example.com", "pat")
	h.backlog(1)
	raise := func(ask flow.AskType, question string) {
		h.ok(h.eng.RaiseFlag(ctx, "pat", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, ask, question, "pat"))
	}
	set := func(mode, every string) int64 {
		return h.ok(h.eng.SetSlackPreference(ctx, "pat", "", flow.SlackPreference{Mode: mode, Every: every})).Events[0].Seq
	}
	assertDue := func(seq int64) flow.SlackDigestKey {
		t.Helper()
		keys := h.eng.DueSlackDigests()
		if seq == 0 {
			if len(keys) != 0 {
				t.Fatalf("not due: %+v", keys)
			}
			return flow.SlackDigestKey{}
		}
		want := flow.SlackDigestKey{Person: "pat", BasisSeq: seq}
		if len(keys) != 1 || keys[0] != want {
			t.Fatalf("got %+v, want %+v", keys, want)
		}
		return keys[0]
	}
	first := set("digest", "1h")
	raise(flow.AskAnswer, "Expired")
	raise(flow.AskDecide, "Closed")
	h.ok(h.eng.ResolveFlag(ctx, "pat", "", "F2", "yes"))
	h.clock.advance(59 * time.Minute)
	set("digest", "1h")
	h.clock.advance(time.Minute - time.Nanosecond)
	assertDue(0)
	h.clock.advance(time.Nanosecond)
	key := assertDue(first)
	if asks := h.eng.SlackDigestInbox(key); len(asks) != 0 {
		t.Fatalf("closed or expired asks in digest: %+v", asks)
	}
	raise(flow.AskDecide, "Open after due")
	if asks := h.eng.SlackDigestInbox(key); len(asks) != 1 || asks[0].Question != "Open after due" {
		t.Fatalf("due inbox did not pick up new ask: %+v", asks)
	}
	posted := flow.SlackDigestSent{SlackDigestKey: key, Channel: "D123", TS: "12.001", Listed: 1}
	firstReceipt := h.ok(h.eng.RecordSlackDigestSent(ctx, posted)).Events[0].Seq
	h.clock.advance(time.Hour - time.Nanosecond)
	assertDue(0)
	h.clock.advance(time.Nanosecond)
	assertDue(firstReceipt)
	set("off", "")
	h.clock.advance(12 * time.Hour)
	assertDue(0)
	reentry := set("digest", "1h")
	h.clock.advance(time.Hour - time.Nanosecond)
	assertDue(0)
	h.clock.advance(time.Nanosecond)
	staleKey := assertDue(reentry)
	changed := set("digest", "4h")
	h.clock.advance(3 * time.Hour)
	posted.SlackDigestKey, posted.TS = staleKey, "13.001"
	h.ok(h.eng.RecordSlackDigestSent(ctx, posted))
	h.clock.advance(time.Hour - time.Nanosecond)
	assertDue(0)
	h.clock.advance(time.Nanosecond)
	assertDue(changed)
	h.eng = h.reload()
	assertDue(changed)
	set("each", "")
	assertDue(0)
	reentered := set("digest", "24h")
	h.clock.advance(23 * time.Hour)
	posted.BasisSeq, posted.TS = changed, "14.001"
	h.ok(h.eng.RecordSlackDigestSent(ctx, posted))
	h.clock.advance(time.Hour - time.Nanosecond)
	assertDue(0)
	h.clock.advance(time.Nanosecond)
	assertDue(reentered)
	h.eng = h.reload()
	staleKey = assertDue(reentered)
	set("off", "")
	posted.SlackDigestKey, posted.TS = staleKey, "15.001"
	h.ok(h.eng.RecordSlackDigestSent(ctx, posted))
	h.clock.advance(24 * time.Hour)
	assertDue(0)
	h.eng = h.reload()
	assertDue(0)
}

func TestSlackDigestReceiptAcknowledgement(t *testing.T) {
	for _, fault := range []string{"append failed", "empty", "duplicate", "wrong sequence", "wrong time", "wrong payload", "conflicting tail", "lost acknowledgement", "lost acknowledgement and read"} {
		t.Run(fault, func(t *testing.T) {
			ctx := flow.WithAuth(t.Context(), "https://example.com", "pat")
			storage, err := store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "events.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer storage.Close()
			wrapped := &askReceiptStore{Store: storage, mode: fault}
			clock := newClock()
			open := func(st flow.Store) *flow.Engine {
				t.Helper()
				eng, err := flow.NewEngine(ctx, flow.DefaultConfig(), st, clock.Now)
				if err != nil {
					t.Fatal(err)
				}
				return eng
			}
			eng := open(wrapped)
			h := &harness{t: t, eng: eng}
			h.backlog(1)
			pref := flow.SlackPreference{Mode: "digest", Every: "1h"}
			before := h.ok(eng.SetSlackPreference(ctx, "pat", "digest", pref)).Events[0].Seq
			clock.advance(time.Hour)
			receipt := flow.SlackDigestSent{SlackDigestKey: eng.DueSlackDigests()[0], Channel: "D1", TS: "123.000001", Listed: 1}
			watch := eng.Changed()
			result, err := eng.RecordSlackDigestSent(ctx, receipt)
			if fault == "lost acknowledgement" {
				if err != nil || !result.Duplicate || eng.LastSeq() != before+1 {
					t.Fatalf("did not reconcile committed receipt: %+v, %v", result, err)
				}
			} else if err == nil || eng.Seen(receipt.RequestID()) || eng.LastSeq() != before {
				t.Fatalf("confirmed unproven receipt: %+v, %v", result, err)
			} else {
				select {
				case <-watch:
					t.Fatal("unproven receipt notified watchers")
				default:
				}
			}
			pref.Every = "4h"
			if fault == "conflicting tail" || fault == "lost acknowledgement and read" {
				if keys := eng.DueSlackDigests(); len(keys) != 0 {
					t.Fatalf("sends weren't suppressed: %+v", keys)
				}
				if _, err := eng.SetSlackPreference(ctx, "pat", "new-pref", pref); err == nil {
					t.Fatal("settings bypassed receipt uncertainty")
				}
				wantStatus := http.StatusInternalServerError
				wantError := flow.Error{Code: "internal", Message: errSlackReceiptRead.Error()}
				if fault == "conflicting tail" {
					wantStatus = http.StatusConflict
					wantError = flow.Error{Code: flow.CodeConflict, Message: "unexpected event tail while reconciling Slack receipt"}
				}
				request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/tick", nil)
				request.Header.Set(api.HeaderRequestID, "tick")
				response := httptest.NewRecorder()
				api.Handler(eng).ServeHTTP(response, request)
				var tickError flow.Error
				if err := json.Unmarshal(response.Body.Bytes(), &tickError); err != nil || response.Code != wantStatus || tickError != wantError {
					t.Fatalf("tick returned %d %s; want %d %+v", response.Code, response.Body, wantStatus, wantError)
				}
				if eng.Seen("tick") || eng.Seen(receipt.RequestID()) || eng.Changed() != watch {
					t.Fatal("failed tick projected an unproven receipt or bound the request")
				}
				stored, err := storage.Load(ctx)
				if err != nil || len(stored) == 0 || stored[len(stored)-1].Seq != before+1 || stored[len(stored)-1].ID != receipt.RequestID()+"/0" {
					t.Fatalf("failed tick changed the durable tail: %+v (%v)", stored, err)
				}
				if _, err := eng.SetOwner(ctx, "pat", "move", "I1", "sam"); err == nil || eng.LastSeq() != before {
					t.Fatal("normal write bypassed receipt uncertainty", err)
				}
			}
			if fault == "conflicting tail" {
				return
			}
			wrapped.mode, wrapped.blockLoad = "", false
			if fault == "lost acknowledgement and read" {
				if tick := h.ok(eng.TickRequest(ctx, "tick")); len(tick.Events) != 0 || eng.LastSeq() != before+2 {
					t.Fatalf("tick did not project recovered tail first: %+v", tick)
				}
			}
			exact := h.ok(eng.RecordSlackDigestSent(ctx, receipt))
			var got flow.SlackDigestSent
			if ev := exact.Events[0]; ev.Seq != before+1 || ev.ID != receipt.RequestID()+"/0" || ev.Auth != nil || json.Unmarshal(ev.Data, &got) != nil || got != receipt {
				t.Fatalf("unexpected receipt: %+v, %+v", ev, got)
			}
			lost := fault == "lost acknowledgement" || fault == "lost acknowledgement and read"
			if exact.Duplicate != lost || (lost && wrapped.receiptAppends != 1) {
				t.Fatalf("duplicate=%v receipt appends=%d", exact.Duplicate, wrapped.receiptAppends)
			}
			select {
			case <-watch:
			default:
				t.Fatal("durable receipt did not notify watchers")
			}
			eng = open(storage)
			if keys := eng.DueSlackDigests(); len(keys) != 0 {
				t.Fatalf("committed receipt did not survive restart: %+v", keys)
			}
			watch = eng.Changed()
			if retry := h.ok(eng.RecordSlackDigestSent(ctx, receipt)); !retry.Duplicate {
				t.Fatal("restart did not index receipt")
			}
			select {
			case <-watch:
				t.Fatal("exact duplicate notified watchers again")
			default:
			}
			receipt.TS = "123.000002"
			_, err = eng.RecordSlackDigestSent(ctx, receipt)
			wantCode(t, err, flow.CodeConflict)
		})
	}
}

func TestSlackDigestReceiptReconcilesBeforeDirectWriterChecks(t *testing.T) {
	ctx := flow.WithAuth(t.Context(), "https://example.com", "pat")
	storage, err := store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer storage.Close()
	wrapped := &askReceiptStore{Store: storage}
	clock := newClock()
	eng, err := flow.NewEngine(ctx, flow.DefaultConfig(), wrapped, clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, eng: eng}
	h.ok(eng.SetSlackPreference(ctx, "pat", "", flow.SlackPreference{Mode: "digest", Every: "1h"}))
	clock.advance(time.Hour)
	prior := flow.SlackDigestSent{SlackDigestKey: eng.DueSlackDigests()[0], Channel: "D1", TS: "123.000001", Listed: 1}
	h.ok(eng.RecordSlackDigestSent(ctx, prior))
	clock.advance(time.Hour)
	receipt := flow.SlackDigestSent{SlackDigestKey: eng.DueSlackDigests()[0], Channel: "D1", TS: "123.000002", Listed: 1}
	wrapped.mode = "lost acknowledgement and read"
	before, watch := eng.LastSeq(), eng.Changed()
	if _, err := eng.RecordSlackDigestSent(ctx, receipt); !errors.Is(err, errSlackReceiptRead) {
		t.Fatalf("expected unresolved receipt, got %v", err)
	}
	if result, err := eng.RecordSlackDigestSent(ctx, prior); !errors.Is(err, errSlackReceiptRead) || result.Duplicate {
		t.Fatalf("indexed receipt bypassed reconciliation: %+v, %v", result, err)
	}
	if _, err := eng.SeedOwners(ctx, "pat", nil); !errors.Is(err, errSlackReceiptRead) {
		t.Fatalf("no-op owner seeding bypassed receipt reconciliation: %v", err)
	}
	if _, err := eng.AddRule(ctx, "pat", "rule", "missing", flow.RuleSpec{}); !errors.Is(err, errSlackReceiptRead) {
		t.Fatalf("rule command validated against unreconciled state: %v", err)
	}
	if _, err := eng.RecordSlackDelivery(ctx, "missing", false, flow.SlackReceipt{}); !errors.Is(err, errSlackReceiptRead) {
		t.Fatalf("proposal receipt validated against unreconciled state: %v", err)
	}
	if eng.LastSeq() != before || eng.Changed() != watch {
		t.Fatal("unresolved receipt changed the engine sequence or watch channel")
	}
	wrapped.blockLoad = false
	_, err = eng.AddRule(ctx, "pat", "rule", "missing", flow.RuleSpec{})
	wantCode(t, err, flow.CodeNotFound)
	if eng.LastSeq() != before+1 || !eng.Seen(receipt.RequestID()) || eng.Seen("rule") {
		t.Fatal("rule command did not recover just the durable receipt before validation")
	}
	select {
	case <-watch:
	default:
		t.Fatal("recovered receipt did not notify watchers")
	}
	watch = eng.Changed()
	if result := h.ok(eng.RecordSlackDigestSent(ctx, receipt)); !result.Duplicate || wrapped.receiptAppends != 2 || eng.Changed() != watch {
		t.Fatal("receipt retry appended or notified again")
	}
}

func TestSlackDigestReplayRejectsMalformedReceipt(t *testing.T) {
	now := newClock().Now()
	setting := flow.Event{Seq: 1, ID: "setting/0", Type: flow.EvPersonSettingSet, At: now, Actor: "pat",
		Data: json.RawMessage(`{"person":"pat","notify_slack":{"mode":"digest","every":"1h"}}`)}
	const payload = `{"person":"pat","basis_seq":1,"channel":"D1","ts":"12.345","listed":1,"more":0}`
	for _, test := range []struct {
		name   string
		mutate func(*flow.Event)
	}{
		{"skipped sequence", func(ev *flow.Event) { ev.Seq++ }},
		{"wrong request ID", func(ev *flow.Event) { ev.ID = "slack-digest:pat:1/1" }},
		{"wrong actor", func(ev *flow.Event) { ev.Actor = "pat" }},
		{"authenticated", func(ev *flow.Event) { ev.Auth = &flow.EventAuth{} }},
		{"wrong basis", func(ev *flow.Event) {
			ev.Data = json.RawMessage(strings.Replace(payload, `"basis_seq":1`, `"basis_seq":2`, 1))
		}},
		{"invalid coordinates", func(ev *flow.Event) {
			ev.Data = json.RawMessage(strings.Replace(payload, `"12.345"`, `"not-a-timestamp"`, 1))
		}},
		{"invalid listed", func(ev *flow.Event) {
			ev.Data = json.RawMessage(strings.Replace(payload, `"listed":1`, `"listed":21`, 1))
		}},
		{"negative overflow", func(ev *flow.Event) { ev.Data = json.RawMessage(strings.Replace(payload, `"more":0`, `"more":-1`, 1)) }},
		{"missing overflow", func(ev *flow.Event) { ev.Data = json.RawMessage(strings.Replace(payload, `,"more":0`, "", 1)) }},
		{"null overflow", func(ev *flow.Event) {
			ev.Data = json.RawMessage(strings.Replace(payload, `"more":0`, `"more":null`, 1))
		}},
		{"duplicate overflow", func(ev *flow.Event) {
			ev.Data = json.RawMessage(strings.Replace(payload, `"more":0`, `"more":1,"more":0`, 1))
		}},
		{"unexpected field", func(ev *flow.Event) {
			ev.Data = json.RawMessage(strings.Replace(payload, `"more":0`, `"more":0,"asks":[]`, 1))
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			st := flow.NewState()
			if err := st.Apply(setting); err != nil {
				t.Fatal(err)
			}
			event := flow.Event{Seq: 2, ID: "slack-digest:pat:1/0", Type: flow.EvSlackDigestSent, At: now.Add(time.Hour), Actor: "metronome", Data: json.RawMessage(payload)}
			test.mutate(&event)
			if err := st.Apply(event); err == nil {
				t.Fatalf("replay accepted malformed receipt: %+v", event)
			}
		})
	}
}
