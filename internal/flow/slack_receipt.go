package flow

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"unicode/utf8"
)

func decodeSlackReceipt[Payload SlackAskMessage | SlackDigestSent](data json.RawMessage) (Payload, error) {
	var receipt Payload
	if !utf8.Valid(data) {
		return receipt, fail(CodeConflict, "invalid Slack receipt UTF-8")
	}
	if err := json.Unmarshal(data, &receipt); err != nil {
		return receipt, err
	}
	encoded, err := json.Marshal(receipt)
	if err != nil {
		return receipt, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &fields); err != nil {
		return receipt, err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	start, _ := decoder.Token()
	invalid := fail(CodeConflict, "invalid Slack receipt payload fields")
	if start != json.Delim('{') {
		return receipt, invalid
	}
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return receipt, err
		}
		name, ok := key.(string)
		if !ok || fields[name] == nil {
			return receipt, invalid
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return receipt, err
		}
		if bytes.Equal(value, []byte("null")) {
			return receipt, invalid
		}
		delete(fields, name)
	}
	if len(fields) != 0 {
		return receipt, invalid
	}
	return receipt, nil
}

func slackPayloadMatches[Payload SlackAskMessage | SlackDigestSent](actual, expected json.RawMessage) bool {
	got, err := decodeSlackReceipt[Payload](actual)
	want, expectedErr := decodeSlackReceipt[Payload](expected)
	return err == nil && expectedErr == nil && reflect.DeepEqual(got, want)
}

func sameSlackReceipt(actual, expected Event) bool {
	if actual.ID != expected.ID || actual.Type != expected.Type || actual.Actor != expected.Actor || actual.Auth != nil {
		return false
	}
	switch expected.Type {
	case EvSlackAskMessage:
		return slackPayloadMatches[SlackAskMessage](actual.Data, expected.Data)
	case EvSlackDigestSent:
		return slackPayloadMatches[SlackDigestSent](actual.Data, expected.Data)
	}
	return false
}

func sameStoredEvent(left, right Event) bool {
	return left.Seq == right.Seq && left.ID == right.ID && left.Type == right.Type && left.Actor == right.Actor &&
		left.At.Equal(right.At) && bytes.Equal(left.Data, right.Data) && reflect.DeepEqual(left.Auth, right.Auth)
}

func sameSlackAppend(actual, expected Event) bool {
	return actual.Seq == expected.Seq && actual.At.Equal(expected.At) && sameSlackReceipt(actual, expected)
}

func (e *Engine) reconcileSlackReceipt(ctx context.Context) error {
	if err := e.reconcileSlackApprovals(ctx); err != nil {
		return err
	}
	expected := e.uncertainSlackReceipt
	if expected == nil {
		return nil
	}
	stored, err := e.store.Load(ctx)
	if err != nil {
		return err
	}
	known := len(e.events)
	if len(stored) < known || len(stored) > known+1 || !slices.EqualFunc(stored[:known], e.events, sameStoredEvent) {
		return fail(CodeConflict, "unexpected event history while reconciling Slack receipt")
	}
	if len(stored) > known {
		if !sameSlackAppend(stored[known], *expected) {
			return fail(CodeConflict, "unexpected event tail while reconciling Slack receipt")
		}
		if err := e.projectAppend(stored[known:]); err != nil {
			return err
		}
	}
	e.uncertainSlackReceipt = nil
	return nil
}

func (e *Engine) recordSlackReceipt(ctx context.Context, requestID, typ string, payload any, validate func() error) (Result, error) {
	d := e.newDecider(e.clock(), "metronome", requestID)
	d.emit(typ, payload)
	expected := d.events[0]
	indexed := func() (Result, bool, error) {
		if index, ok := e.requestStart(requestID); ok {
			event := e.events[index]
			if _, extra := e.byID[eventID(requestID, 1)]; extra || event.Seq <= 0 || !sameSlackReceipt(event, expected) {
				return Result{}, true, fail(CodeConflict, "Slack key belongs to a different receipt")
			}
			return Result{Events: []Event{event}, Duplicate: true}, true, nil
		}
		return Result{}, false, nil
	}
	if err := e.reconcileSlackReceipt(ctx); err != nil {
		return Result{}, err
	}
	if result, ok, err := indexed(); ok {
		return result, err
	}
	if err := validate(); err != nil {
		return Result{}, err
	}
	expected.Seq = e.state.lastSeq + 1
	stored, err := e.store.Append(ctx, d.events)
	if err == nil && len(stored) == 1 && sameSlackAppend(stored[0], expected) {
		if err := e.projectAppend(stored); err != nil {
			e.uncertainSlackReceipt = &expected
			return Result{}, err
		}
		return Result{Events: stored}, nil
	}
	e.uncertainSlackReceipt = &expected
	if reconcileErr := e.reconcileSlackReceipt(ctx); reconcileErr != nil {
		return Result{}, reconcileErr
	}
	if result, ok, indexErr := indexed(); ok {
		return result, indexErr
	}
	if err == nil {
		return Result{}, fail(CodeConflict, "store did not acknowledge Slack receipt")
	}
	return Result{}, err
}
