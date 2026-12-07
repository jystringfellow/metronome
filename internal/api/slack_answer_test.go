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

func TestDirectSlackAnswerEventVisibility(t *testing.T) {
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
	ok(f.eng.RaiseFlag(ctx, "planner", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Format?", "pat"))
	var ask flow.SlackAsk
	for _, candidate := range f.eng.SlackAsks() {
		if candidate.Action == "answer" {
			ask = candidate
		}
	}
	if ask.FlagID == "" {
		t.Fatal("no answer action")
	}
	receipt := flow.SlackAskMessage{SlackAskSpan: ask.SlackAskSpan, Op: flow.SlackAskPost, Action: "answer", Recipient: "USECRET", SlackAskCoordinates: flow.SlackAskCoordinates{Team: "TSECRET", Channel: "DSECRET", TS: "123.000987"}}
	recorded := ok(f.eng.RecordSlackAskMessage(ctx, receipt))
	answer := ok(f.eng.AnswerSlackAsk(ctx, "pat", ask.FlagID, ask.OwnedSeq, "CSV", flow.SlackDecision{Team: receipt.Team, User: receipt.Recipient, Channel: receipt.Channel, TS: receipt.TS}))
	for _, actor := range []string{"pat", "operator", ""} {
		var cookies []*http.Cookie
		if actor != "" {
			cookies = []*http.Cookie{f.signIn(actor, actor+"-sub", time.Hour)}
		} else {
			options := f.options
			options.AnonymousReads = true
			f.use(options, false)
		}
		response := f.request(boardRequest{method: "GET", path: fmt.Sprintf("/v1/events?after=%d", recorded.Events[0].Seq-1), cookies: cookies})
		response.check(t, 200)
		payload := string(response.data)
		for _, secret := range []string{receipt.Channel, receipt.TS, receipt.RequestID()} {
			if strings.Contains(payload, secret) {
				t.Fatal("receipt exposed", payload)
			}
		}
		var events []flow.Event
		if err := json.Unmarshal(response.data, &events); err != nil {
			t.Fatal(err)
		}
		found := false
		for _, ev := range events {
			if ev.Type == flow.EvSlackAskMessage && (string(ev.Data) != `{"redacted":true}` || !strings.HasPrefix(ev.ID, "redacted-slack-")) {
				t.Fatal("unredacted receipt", ev)
			}
			if ev.ID != answer.Events[0].ID {
				continue
			}
			found = true
			var data map[string]any
			json.Unmarshal(ev.Data, &data)
			if ev.Actor != "pat" || data["flag_id"] != ask.FlagID || data["via"] != "slack" {
				t.Fatal("missing answer metadata", ev)
			}
			if actor == "" {
				if data["slack_team_id"] != nil || data["slack_user_id"] != nil {
					t.Fatal("audit exposed", data)
				}
			} else if data["slack_team_id"] != receipt.Team || data["slack_user_id"] != receipt.Recipient {
				t.Fatal("audit missing", data)
			}
		}
		if !found {
			t.Fatal("answer missing")
		}
	}
}
