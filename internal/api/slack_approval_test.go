package api_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestDirectSlackApprovalEventVisibility(t *testing.T) {
	for _, amend := range []bool{false, true} {
		t.Run(fmt.Sprint(amend), func(t *testing.T) {
			f := newBoardFixture(t, false)
			ok := func(result flow.Result, err error) flow.Result {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
				return result
			}
			ctx := t.Context()
			tier := 1
			ok(f.eng.AddOwner(ctx, "operator", "", "default", "pat"))
			ok(f.eng.SyncBacklog(ctx, "operator", "", "", []flow.BacklogItem{{Ref: "ACME-1", Title: "Export", Owner: "pat", PredictedTier: &tier}}))
			ok(f.eng.StartPlan(ctx, "planner", "", "", "I1"))
			ok(f.eng.ProposePlanWithDecisions(ctx, "planner", "", "I1", []flow.SliceSpec{{Title: "Export", Repo: "acme/app"}}, []flow.PlanDecision{{Question: "Format?", Assumed: "CSV", Affects: []int{1}}}, "pat"))
			if amend {
				var revision int64
				f.eng.View(func(s *flow.State) { revision = s.Items["I1"].ProposalRevision })
				ok(f.eng.ApprovePlanDecisions(ctx, "pat", "", "I1", nil, &revision, nil))
				f.eng.View(func(s *flow.State) { revision = s.Items["I1"].DecisionRevision })
				ok(f.eng.DecidePlan(ctx, "pat", "", "I1", &revision, []flow.DecisionOverride{{Decision: 1, Answer: "JSON"}}))
				result := ok(f.eng.ClaimPlan(flow.WithAuth(ctx, f.issuer.URL, "planner-sub"), "planner", "", "planner", "", "I1"))
				claim, valid := flow.PlanClaimFrom(result)
				if !valid {
					t.Fatal(result)
				}
				grant, err := f.eng.RunGrant(result.RunToken)
				if err != nil {
					t.Fatal(err)
				}
				ok(f.eng.ProposePlanForRun(flow.WithRunGrant(ctx, grant), "planner", "", claim.RunID, "I1", []flow.SliceSpec{{Replaces: 1, Title: "Export JSON", Repo: "acme/app"}}))
			}
			var ask flow.SlackAsk
			for _, candidate := range f.eng.SlackAsks() {
				if candidate.Action == "approve" {
					ask = candidate
				}
			}
			if ask.FlagID == "" {
				t.Fatal("no approval action")
			}
			receipt := flow.SlackAskMessage{SlackAskSpan: ask.SlackAskSpan, Op: flow.SlackAskPost, SlackAskCoordinates: flow.SlackAskCoordinates{Team: "TSECRET", Channel: "DSECRET", TS: "123.000987"}, Recipient: "USECRET", Action: "approve", PlanRevision: ask.PlanRevision, AmendRevision: ask.AmendRevision, Tier: &ask.Tier}
			receiptResult := ok(f.eng.RecordSlackAskMessage(ctx, receipt))
			approved := ok(f.eng.ApproveSlackPlan(ctx, "pat", ask.FlagID, ask.OwnedSeq, flow.SlackDecision{Team: receipt.Team, User: receipt.Recipient, Channel: receipt.Channel, TS: receipt.TS}))
			approval := approved.Events[len(approved.Events)-1]
			for _, actor := range []string{"pat", "operator", ""} {
				var cookies []*http.Cookie
				if actor != "" {
					cookies = []*http.Cookie{f.signIn(actor, actor+"-sub", time.Hour)}
				}
				if actor == "" {
					options := f.options
					options.AnonymousReads = true
					f.use(options, false)
				}
				response := f.request(boardRequest{method: "GET", path: fmt.Sprintf("/v1/events?after=%d", receiptResult.Events[0].Seq-1), cookies: cookies})
				response.check(t, 200)
				payload := string(response.data)
				if strings.Contains(payload, receipt.Channel) || strings.Contains(payload, receipt.TS) || strings.Contains(payload, receipt.RequestID()) {
					t.Fatal("routing receipt exposed", payload)
				}
				var events []flow.Event
				if err := json.Unmarshal(response.data, &events); err != nil {
					t.Fatal(err)
				}
				for _, ev := range events {
					if ev.Type == flow.EvSlackAskMessage {
						if string(ev.Data) != `{"redacted":true}` || !strings.HasPrefix(ev.ID, "redacted-slack-") {
							t.Fatal(ev)
						}
					}
				}
				found := false
				for _, ev := range events {
					if ev.ID != approval.ID {
						continue
					}
					found = true
					var data map[string]any
					if err := json.Unmarshal(ev.Data, &data); err != nil {
						t.Fatal(err)
					}
					if ev.Actor != "pat" || data["item_id"] != "I1" || data["via"] != "slack" || data["revision"] == nil {
						t.Fatal("lost approval fields", ev)
					}
					if actor == "" {
						if data["slack_team_id"] != nil || data["slack_user_id"] != nil {
							t.Fatal("audit IDs exposed", data)
						}
					} else if data["slack_team_id"] != receipt.Team || data["slack_user_id"] != receipt.Recipient {
						t.Fatal("authorized audit missing", data)
					}
				}
				if !found {
					t.Fatal("approval absent")
				}
			}
		})
	}
}
