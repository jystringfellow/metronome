package flow

import (
	"context"
	"encoding/json"
)

type SlackPreference struct {
	Mode  string `json:"mode"`
	Every string `json:"every,omitempty"`
}

type PersonSettings struct {
	NotifySlack SlackPreference `json:"notify_slack"`
}

type personSettingSet struct {
	Person string `json:"person"`
	PersonSettings
}

func (pref SlackPreference) Valid() bool {
	switch pref.Mode {
	case "each", "off":
		return pref.Every == ""
	case "digest":
		return pref.Every == "1h" || pref.Every == "4h" || pref.Every == "24h"
	}
	return false
}

func (s *State) PersonSettings(person string) PersonSettings {
	if settings, ok := s.personSettings[person]; ok {
		return settings
	}
	return PersonSettings{NotifySlack: SlackPreference{Mode: "each"}}
}

func (e *Engine) SetSlackPreference(ctx context.Context, actor, requestID string, pref SlackPreference) (Result, error) {
	if actor == "" || VerifiedAuth(ctx) == nil {
		return Result{}, fail(CodeForbidden, "personal settings need a verified sign-in")
	}
	if !pref.Valid() {
		return Result{}, fail(CodeInvalid, "choose Slack mode each, off, or digest with every set to 1h, 4h, or 24h")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.reconcileSlackReceipt(ctx); err != nil {
		return Result{}, err
	}
	payload := personSettingSet{Person: actor, PersonSettings: PersonSettings{NotifySlack: pref}}
	if index, ok := e.requestStart(requestID); ok {
		event := e.events[index]
		var prior personSettingSet
		if event.Type != EvPersonSettingSet || event.Actor != actor || !sameClaimIdentity(event.Auth, AuthFrom(ctx)) ||
			json.Unmarshal(event.Data, &prior) != nil || prior != payload ||
			(index+1 < len(e.events) && e.events[index+1].ID == eventID(requestID, 1)) {
			return Result{}, fail(CodeConflict, "request ID belongs to a different settings operation")
		}
		return Result{Events: []Event{event}, Duplicate: true}, nil
	}
	d := e.newDecider(e.clock(), actor, requestID)
	d.emit(EvPersonSettingSet, payload)
	return e.commit(ctx, d)
}

func (s *State) applyPersonSetting(event Event) error {
	var payload personSettingSet
	if err := json.Unmarshal(event.Data, &payload); err != nil {
		return err
	}
	if payload.Person == "" || event.Actor != payload.Person || !payload.NotifySlack.Valid() {
		return fail(CodeInvalid, "invalid personal Slack setting")
	}
	s.applySlackDigestPreference(event, payload.Person, payload.NotifySlack)
	s.personSettings[payload.Person] = payload.PersonSettings
	return nil
}
