package cli

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
)

func closedHeartbeatResponse(reasons ...string) *http.Response {
	reason := flow.CloseSuperseded
	if len(reasons) > 0 {
		reason = reasons[0]
	}
	return &http.Response{StatusCode: 409, Body: io.NopCloser(strings.NewReader(fmt.Sprintf(`{"code":"conflict","message":"run R1 is closed (%s)"}`, reason)))}
}

func serverClosureBrief(stage string) brief {
	claim := api.BriefClaim{Stage: stage, RunID: "R1", ItemID: "I1", SliceID: "I1.1", Workstream: "default", LeaseUntil: time.Now().Add(time.Hour)}
	b := brief{Brief: api.Brief{Claim: claim, Item: api.BriefItem{ID: "I1"}}}
	switch stage {
	case "plan":
		b.Plan = &api.PlanningBrief{Claim: flow.PlanClaim{RunID: "R1", ItemID: "I1", LeaseUntil: claim.LeaseUntil}, Item: api.PlanningItem{BriefItem: api.BriefItem{ID: "I1"}}}
	case "release":
		b.Release = &api.ReleaseBrief{Claim: flow.ReleaseClaim{RunID: "R1", ItemID: "I1", LeaseUntil: claim.LeaseUntil}, Item: api.ReleaseItem{BriefItem: api.BriefItem{ID: "I1"}}}
	}
	return b
}

func serverClosureArtifact(stage string) string {
	switch stage {
	case "plan":
		return `printf '%s' '[{"title":"Example","repo":"acme/app"}]' > "$METRONOME_PLAN_FILE"`
	case "release":
		return `printf '%s' '{"outcome":"released","summary":"Verified","evidence":"https://example.com/release"}' > "$METRONOME_RELEASE_FILE"`
	default:
		return `printf example > "$METRONOME_BRANCH_FILE"`
	}
}

func closedRunResponse(reasons ...string) *http.Response {
	reason := flow.CloseSuperseded
	if len(reasons) > 0 {
		reason = reasons[0]
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(fmt.Sprintf(`{"id":"R1","closed":true,"closed_reason":"%s"}`, reason)))}
}
