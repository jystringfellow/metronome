package flow

import "context"

const EvWorkstreamOwnerOnClaimSet = "workstream_owner_on_claim_set"

type ownerOnClaimSet struct {
	Workstream   string `json:"workstream"`
	OwnerOnClaim string `json:"owner_on_claim"`
}

func ValidateOwnerOnClaim(value string) error {
	if value != "keep" && value != "driver" {
		return fail(CodeInvalid, "owner_on_claim must be keep or driver")
	}
	return nil
}

func (ws Workstream) OwnerOnClaimSetting() string {
	if ws.OwnerOnClaim == "" {
		return "keep"
	}
	return ws.OwnerOnClaim
}

func (e *Engine) SetOwnerOnClaim(ctx context.Context, actor, requestID, workstream, value string) (Result, error) {
	return e.manage(ctx, actor, requestID, workstream, func(d *decider, ws *Workstream) error {
		if err := ValidateOwnerOnClaim(value); err != nil {
			return err
		}
		if ws.OwnerOnClaimSetting() != value {
			d.emit(EvWorkstreamOwnerOnClaimSet, ownerOnClaimSet{workstream, value})
		}
		return nil
	})
}
