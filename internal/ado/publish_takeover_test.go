package ado

import (
	"strings"
	"testing"
)

const (
	takeoverJSON = `,"takeover":{"assignee":"pat@example.com","state":"Active"}`
	takeTagOp    = `{"op":"add","path":"/fields/System.Tags","value":"metronome:claimed:laptop-a"}`
	removeTagOp  = `{"op":"add","path":"/fields/System.Tags","value":""}`
	doneStateOp  = `{"op":"add","path":"/fields/System.State","value":"Done"}`
)

func takenRecord(record string) string {
	return strings.TrimSuffix(record, "}\n") + takeoverJSON + "}\n"
}

func takeoverPatch(ops ...string) string {
	return `[{"op":"test","path":"/rev","value":3},` + strings.Join(ops, ",") + "]"
}

func TestAdoptedTakeoverUsesLiveStateButStillProtectsClaim(t *testing.T) {
	options := publishOptions(t, `{"items":{"AB#12":{"state":"Closed","assigned":"old@example.com","adopted_seq":1},"AB#13":{"state":"Active"}}}`)
	options.TakeAssigned = []string{"pat@example.com"}
	item := func(state, tags string) string { return fixtureItem(3, "acme", state, "pat@example.com", tags, "") }
	adopted := func(record, seq string) string {
		return `{"seq":` + seq + `,"adopted_seq":5,` + strings.SplitN(takenRecord(record), ",", 2)[1]
	}
	az := fakePublishAZ(t, batch(item("New", "")), azExchange{body: takeoverPatch(takeTagOp), response: fixtureItem(4, "acme", "New", "pat@example.com", claimTag, "")})
	if _, notes, err := publishRound(t, az, options, adopted(claimRecord, "6")); err != nil || notes != "" {
		t.Fatal(notes, err)
	}
	state, err := loadPublishState(options.StateFile)
	entry := state.Items["AB#12"]
	if err != nil || !entry.Taken || entry.AdoptedSeq != 5 || entry.State != "" || entry.Assigned != "" || state.Items["AB#13"].State != "Active" {
		t.Fatalf("wrong post-claim state: %+v %v", state, err)
	}
	options.Mapping["submitted"] = "Resolved"
	const resolved = `{"op":"add","path":"/fields/System.State","value":"Resolved"}`
	az = fakePublishAZ(t, batch(item("New", claimTag)), azExchange{body: takeoverPatch(resolved), response: fixtureItem(4, "acme", "Resolved", "pat@example.com", claimTag, "")})
	submitted := strings.Replace(claimRecord, `"claimed"`, `"submitted"`, 1)
	if _, notes, err := publishRound(t, az, options, adopted(submitted, "7")); err != nil || notes != "" {
		t.Fatal(notes, err)
	}
	az = fakePublishAZ(t, batch(item("Active", claimTag)))
	if _, notes, err := publishRound(t, az, options, adopted(submitted, "8")); err != nil || !strings.Contains(notes, "changed since Metronome set Resolved") {
		t.Fatal(notes, err)
	}
}

func TestPublishTakeoverAcrossRounds(t *testing.T) {
	for _, test := range []struct {
		name, live, assignee, initialTag string
		claimOps, doneOps                []string
		removeFlag, noState              bool
	}{
		{name: "unchanged", live: "Active", assignee: "pat@example.com", claimOps: []string{takeTagOp}, doneOps: []string{doneStateOp, removeTagOp}},
		{name: "edited and reassigned before claim", live: "Resolved", assignee: "lee@example.com", claimOps: []string{takeTagOp}, doneOps: []string{removeTagOp}},
		{name: "persisted no-op then flag removed", live: "Resolved", assignee: "lee@example.com", initialTag: claimTag, doneOps: []string{removeTagOp}, removeFlag: true},
		{name: "done alone without state file", live: "Resolved", assignee: "lee@example.com", doneOps: []string{removeTagOp}, noState: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			options := publishOptions(t, `{"items":{"AB#12":{"state":"Old"}}}`)
			options.TakeAssigned = []string{"PAT@example.com"}
			item := func(rev int, state, tags string) string {
				return fixtureItem(rev, "acme", state, test.assignee, tags, "")
			}
			if test.noState {
				options.StateFile = ""
			} else {
				exchanges := []azExchange{batch(item(3, test.live, test.initialTag))}
				if len(test.claimOps) > 0 {
					exchanges = append(exchanges, azExchange{body: takeoverPatch(test.claimOps...), response: item(4, test.live, claimTag)})
				}
				out, notes, err := publishRound(t, fakePublishAZ(t, exchanges...), options, takenRecord(claimRecord))
				if err != nil || notes != "" || (out == "") != (len(test.claimOps) == 0) {
					t.Fatal(out, notes, err)
				}
				state, err := loadPublishState(options.StateFile)
				entry := state.Items["AB#12"]
				if err != nil || !entry.Taken || entry.State != "Active" || entry.Baseline != "takeover" || entry.Assigned != "" {
					t.Fatal(entry, err)
				}
			}
			input := takenRecord(doneRecord)
			if test.removeFlag {
				options.TakeAssigned, input = nil, doneRecord
			}
			finalState := test.live
			if finalState == "Active" {
				finalState = "Done"
			}
			az := fakePublishAZ(t, batch(item(3, test.live, claimTag)), azExchange{body: takeoverPatch(test.doneOps...), response: item(4, finalState, "")})
			_, notes, err := publishRound(t, az, options, input)
			if err != nil || strings.Contains(notes, "changed since takeover (Active)") != (test.live != "Active") || strings.Contains(notes, "changed since Metronome set Active") {
				t.Fatal(notes, err)
			}
			if test.live == "Active" && strings.Contains(notes, "changed since") {
				t.Fatal(notes, err)
			}
			if state, err := loadPublishState(options.StateFile); err != nil || len(state.Items) != 0 {
				t.Fatal(state, err)
			}
		})
	}
}

func TestPublishTakeoverAdoptionAndCustomMapping(t *testing.T) {
	options := publishOptions(t, "null")
	options.TakeAssigned = []string{"pat@example.com"}
	options.Mapping["submitted"] = "Resolved"
	const linkOp = `{"op":"add","path":"/relations/-","value":{"rel":"Hyperlink","url":"https://github.com/acme/app/pull/12","attributes":{"comment":"Metronome slice I3.1"}}}`
	adopted := strings.Replace(takenRecord(prRecord), `"pr_open"`, `"adopted"`, 1)
	az := fakePublishAZ(t, batch(fixtureItem(3, "acme", "Active", "pat@example.com", "", "")), azExchange{body: takeoverPatch(takeTagOp, linkOp), response: fixtureItem(4, "acme", "Active", "pat@example.com", claimTag, prURL)})
	if _, notes, err := publishRound(t, az, options, adopted); err != nil || notes != "" {
		t.Fatal(notes, err)
	}
	for index, live := range []string{"Active", "Closed"} {
		exchanges := []azExchange{batch(fixtureItem(3, "acme", live, "pat@example.com", claimTag, prURL))}
		if live == "Active" {
			exchanges = append(exchanges, azExchange{body: takeoverPatch(`{"op":"add","path":"/fields/System.State","value":"Resolved"}`), response: fixtureItem(4, "acme", "Resolved", "pat@example.com", claimTag, prURL)})
		}
		input := strings.Replace(doneRecord, `"done"`, `"submitted"`, 1)
		if index != 0 {
			input = strings.Replace(input, `"seq":3`, `"seq":4`, 1)
		}
		if _, notes, err := publishRound(t, fakePublishAZ(t, exchanges...), options, input); err != nil || strings.Contains(notes, "changed since Metronome set Resolved") != (live == "Closed") {
			t.Fatal(notes, err)
		}
		if live == "Active" {
			state, err := loadPublishState(options.StateFile)
			if entry := state.Items["AB#12"]; err != nil || entry.State != "Resolved" || entry.Baseline != "metronome" {
				t.Fatal(entry, err)
			}
		}
	}
}

func TestPublishTakeoverKeepRetainsBaseline(t *testing.T) {
	options := publishOptions(t, "null")
	options.TakeAssigned = []string{"pat@example.com"}
	options.Mapping["submitted"] = "Active"
	item := func(rev int, state, tags string) string {
		return fixtureItem(rev, "acme", state, "pat@example.com", tags, "")
	}
	az := fakePublishAZ(t, batch(item(3, "Active", "")), azExchange{body: takeoverPatch(takeTagOp), response: item(4, "Active", claimTag)})
	if _, notes, err := publishRound(t, az, options, takenRecord(claimRecord)); err != nil || notes != "" {
		t.Fatal(notes, err)
	}
	submitted := strings.NewReplacer(`"done"`, `"submitted"`, `"seq":3`, `"seq":2`).Replace(doneRecord)
	if out, notes, err := publishRound(t, fakePublishAZ(t, batch(item(4, "Active", claimTag))), options, submitted); err != nil || out != "" || notes != "" {
		t.Fatal(out, notes, err)
	}
	state, err := loadPublishState(options.StateFile)
	if entry := state.Items["AB#12"]; err != nil || state.Seq != 2 || !entry.Taken || entry.State != "Active" || entry.Baseline != "takeover" {
		t.Fatal(state, err)
	}
	az = fakePublishAZ(t, batch(item(3, "Resolved", claimTag)), azExchange{body: takeoverPatch(removeTagOp), response: item(4, "Resolved", "")})
	if _, notes, err := publishRound(t, az, options, doneRecord); err != nil || !strings.Contains(notes, "changed since takeover (Active)") || strings.Contains(notes, "Metronome set") {
		t.Fatal(notes, err)
	}
}

func TestPublishTakeoverLegacyBaseline(t *testing.T) {
	for _, process := range []string{"scrum", "agile"} {
		t.Run(process, func(t *testing.T) {
			options := publishOptions(t, `{"items":{"AB#12":{"state":"Active","taken":true}}}`)
			options.Mapping, _ = ProcessMapping(process)
			az := fakePublishAZ(t, batch(fixtureItem(3, "acme", "Resolved", "pat@example.com", claimTag, "")), azExchange{body: takeoverPatch(removeTagOp), response: fixtureItem(4, "acme", "Resolved", "pat@example.com", "", "")})
			_, notes, err := publishRound(t, az, options, doneRecord)
			if err != nil || !strings.Contains(notes, "changed since Metronome recorded Active") || strings.Contains(notes, "changed since takeover") || strings.Contains(notes, "Metronome set") {
				t.Fatal(notes, err)
			}
			if state, err := loadPublishState(options.StateFile); err != nil || len(state.Items) != 0 {
				t.Fatal(state, err)
			}
		})
	}
}

func TestPublishTakeoverLegacyWrites(t *testing.T) {
	for _, test := range []struct {
		name, state, assigned string
		list                  []string
	}{
		{name: "no list", state: "null"},
		{name: "unlisted person", state: "null", list: []string{"lee@example.com"}},
		{name: "publisher assignment", state: `{"items":{"AB#12":{"assigned":"pat@example.com"}}}`, assigned: "pat@example.com", list: []string{"pat@example.com"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			options := publishOptions(t, test.state)
			options.TakeAssigned = test.list
			patch := claimPatch
			if test.assigned != "" {
				patch = strings.Replace(patch, `{"op":"add","path":"/fields/System.AssignedTo","value":"pat@example.com"},`, "", 1)
			}
			az := fakePublishAZ(t, batch(fixtureItem(3, "acme", "New", test.assigned, "export", "")), azExchange{body: patch, response: fixtureItem(4, "acme", "Committed", "pat@example.com", "export; "+claimTag, "")})
			if _, notes, err := publishRound(t, az, options, takenRecord(claimRecord)); err != nil || notes != "" {
				t.Fatal(notes, err)
			}
			state, err := loadPublishState(options.StateFile)
			if entry := state.Items["AB#12"]; err != nil || entry.Taken || entry.Assigned != "pat@example.com" || entry.State != "Committed" {
				t.Fatal(entry, err)
			}
		})
	}
}
