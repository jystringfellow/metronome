package flow

import (
	"slices"
	"strings"
)

func (d *decider) ownerDriver(it *Item, actor string, auth *EventAuth, granted, selfClaim, requestVerified bool) (string, bool) {
	ws := d.s.Workstreams[it.Workstream]
	if ws.OwnerOnClaimSetting() != "driver" || !it.OwnerFromSource || it.OwnerDriven || actor == "" || !ValidIdentity(actor) || actor == it.Owner {
		return "", false
	}
	if granted || (auth != nil && auth.RunToken != "") {
		return "", false
	}
	if d.cfg.SignIn {
		if auth == nil || auth.Issuer == "" || auth.Subject == "" {
			return "", false
		}
	} else if selfClaim {
		return "", false
	}
	if slices.Contains(d.cfg.IntakeActors, actor) {
		return "", false
	}
	for _, candidate := range d.s.Workstreams {
		if candidate.RunAs == actor {
			return "", false
		}
	}
	if strings.HasSuffix(strings.ToLower(actor), "[bot]") {
		return "", false
	}
	review := ws.ReviewSettings()
	login := NormalizeBotLogin(actor)
	match := func(entry string) bool { return NormalizeBotLogin(entry) == login }
	if slices.ContainsFunc(review.TrustedBots, match) || slices.ContainsFunc(review.RequiredAIReviewers, match) {
		return "", false
	}
	if !slices.Contains(ws.Owners, actor) && !d.cfg.isOperator(actor) {
		if !d.cfg.SignIn || !requestVerified || !slices.ContainsFunc(d.s.WorkstreamMembers(d.cfg, it.Workstream), func(member MemberView) bool {
			return member.Active && member.Actor == actor
		}) {
			return "", false
		}
	}
	return actor, true
}
