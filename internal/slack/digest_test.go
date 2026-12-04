package slack

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/flow"
)

const digestTestPerson = "pat@example.com"

func (f *askFixture) digest(person, every string) flow.SlackDigestKey {
	f.test.Helper()
	ctx := flow.WithAuth(f.test.Context(), "https://issuer.example.com", person)
	result := f.must(f.eng.SetSlackPreference(ctx, person, "", flow.SlackPreference{Mode: "digest", Every: every}))
	return flow.SlackDigestKey{Person: person, BasisSeq: result.Events[0].Seq}
}

func (f *askFixture) digestAsk(item, question, owner string) string {
	f.test.Helper()
	result := f.must(f.eng.RaiseFlag(f.test.Context(), "bot", "", flow.Subject{Kind: flow.SubjectItem, ID: item}, flow.AskDecide, question, owner))
	var flag struct {
		ID string `json:"flag_id"`
	}
	if err := json.Unmarshal(result.Events[0].Data, &flag); err != nil {
		f.test.Fatal(err)
	}
	return flag.ID
}

func TestSlackDigestInboxAcrossWorkstreamsAndResumeEach(t *testing.T) {
	f := newAskFixture(t)
	ctx := t.Context()
	f.must(f.eng.CreateWorkstream(ctx, "operator", "", "team", flow.PartialLimits{}))
	f.must(f.eng.SyncBacklog(ctx, "operator", "", "team", []flow.BacklogItem{{Ref: "TEAM-1", Title: "Other stream", Owner: digestTestPerson}}))
	old := f.digestAsk("I2", "first question", "")
	f.digestAsk("I2", "keep the individual receipt open", "")
	f.deliver()
	f.digest(digestTestPerson, "1h")
	f.digest("denied@example.com", "1h")
	f.now = f.now.Add(time.Minute)
	f.digestAsk("I1", "second question", "")
	f.digestAsk("I1", "separate denied inbox", "denied@example.com")
	if counts := f.deliver(); len(f.fake.writes) != 2 || len(counts.Skipped) != 0 {
		t.Fatalf("digest got per-ask posts or skips: %+v", counts)
	}
	f.now = f.now.Add(59*time.Minute - time.Nanosecond)
	f.deliver()
	if len(f.fake.writes) != 2 {
		t.Fatal("sent before due")
	}
	f.now = f.now.Add(time.Nanosecond)
	if counts := f.deliver(); counts.Posted != 1 || len(counts.Skipped) != 0 || len(f.fake.writes) != 3 {
		t.Fatalf("expected one digest and no denied skips: %+v, %+v", counts, f.fake.writes)
	}
	digest := f.fake.writes[2]
	first, second := strings.Index(digest.text, "TEAM-1"), strings.Index(digest.text, "ACME-1")
	if digest.channel != "DPAT" || first < 0 || second <= first || !strings.Contains(digest.text, "<"+f.cfg.BoardURL+"|Open on the board>") || strings.Contains(digest.text, "separate denied inbox") {
		t.Fatalf("unexpected workstream inbox: %+v", digest)
	}
	f.must(f.eng.ResolveFlag(ctx, digestTestPerson, "", old, "private answer"))
	f.deliver()
	if len(f.fake.writes) != 4 || f.fake.writes[3].method != "chat.update" || f.fake.writes[3].ts != f.fake.writes[0].ts || strings.Contains(f.fake.writes[3].text, "private answer") {
		t.Fatalf("only the previously sent individual DM should be edited: %+v", f.fake.writes)
	}
	f.digestAsk("I2", "individual span kept open", "")
	f.mode(digestTestPerson, "each")
	f.deliver()
	if f.fake.calls["chat.postMessage"] != 5 || f.fake.calls["chat.update"] != 1 || len(f.fake.writes) != 6 {
		t.Fatalf("return to each did not post only the unreceipted asks: %+v", f.fake.writes)
	}
}

func TestSlackDigestNoEmptyPostOrOffCadenceEdits(t *testing.T) {
	f := newAskFixture(t)
	f.digest(digestTestPerson, "1h")
	f.now = f.now.Add(time.Hour)
	if counts := f.deliver(); counts.Posted != 0 || len(f.fake.calls) != 0 {
		t.Fatalf("empty due inbox touched Slack: %+v, %v", counts, f.fake.calls)
	}
	flag := f.digestAsk("I1", "later ask", "")
	f.digestAsk("I1", "reassigned ask", "")
	f.deliver()
	f.must(f.eng.ResolveFlag(t.Context(), digestTestPerson, "", flag, "private answer"))
	f.digest("sam@example.com", "24h")
	f.must(f.eng.SetOwner(t.Context(), "operator", "", "I1", "sam@example.com"))
	f.now = f.now.Add(time.Hour - time.Nanosecond)
	f.deliver()
	if len(f.fake.writes) != 1 {
		t.Fatalf("closing or transferring a digest ask edited or reminded: %+v", f.fake.writes)
	}
	for _, ev := range f.eng.EventsAfter(0, 0) {
		if ev.Type == flow.EvSlackAskMessage || ev.Type == flow.EvWaitsNotified {
			t.Fatalf("digest emitted a per-ask or notify receipt: %+v", ev)
		}
	}
}

func TestSlackDigestRechecksBeforePost(t *testing.T) {
	for _, method := range []string{"users.lookupByEmail", "conversations.open"} {
		t.Run(method, func(t *testing.T) {
			f := newAskFixture(t)
			f.digest(digestTestPerson, "1h")
			f.digestAsk("I1", "open ask", "")
			f.now = f.now.Add(time.Hour)
			f.fake.hook = func(called string) {
				if called == method {
					f.digest(digestTestPerson, "4h")
				}
			}
			f.deliver()
			if len(f.fake.writes) != 0 {
				t.Fatalf("posted with an old basis: %+v", f.fake.writes)
			}
			f.fake.hook = nil
			f.now = f.now.Add(4 * time.Hour)
			f.deliver()
			if len(f.fake.writes) != 1 {
				t.Fatalf("new basis was not used: %+v", f.fake.writes)
			}
		})
	}
}

func TestSlackDigestPendingRetriesOnlyOriginalReceipt(t *testing.T) {
	for _, fault := range []string{"reject", "lost ack", "lost ack and read"} {
		t.Run(fault, func(t *testing.T) {
			f := newAskFixture(t)
			basis := f.digest(digestTestPerson, "1h")
			f.digestAsk("I1", "open ask", "")
			f.st.digestFault = fault
			f.now = f.now.Add(time.Hour)
			counts := f.deliver()
			wantPending := 1
			if fault == "lost ack" {
				wantPending = 0
			}
			if counts.Posted != 1 || counts.Pending != wantPending {
				t.Fatalf("unexpected initial round: %+v", counts)
			}
			var wantKey flow.SlackDigestKey
			if fault == "reject" {
				wantKey = f.digest(digestTestPerson, "4h")
				f.now = f.now.Add(4 * time.Hour)
				if pending := f.deliver(); pending.Pending != 1 || len(f.fake.writes) != 1 {
					t.Fatalf("posted newer basis while original receipt pending: %+v, %+v", pending, f.fake.writes)
				}
				f.st.digestFault = ""
				f.fake.limited = "chat.postMessage"
			}
			if fault == "lost ack and read" {
				f.now = f.now.Add(30 * time.Minute)
				if pending := f.deliver(); pending.Pending != 1 || len(f.fake.writes) != 1 {
					t.Fatalf("reposted while commit could not be reconciled: %+v", pending)
				}
				f.st.digestReadLost = false
			}
			if retried := f.deliver(); retried.Pending != 0 || len(f.fake.writes) != 1 {
				t.Fatalf("retry reposted or failed to confirm receipt: %+v, %+v", retried, f.fake.writes)
			}
			if fault != "reject" && len(f.st.digestAttempts) != 1 {
				t.Fatalf("retried a committed digest: %+v", f.st.digestAttempts)
			}
			want := flow.SlackDigestSent{SlackDigestKey: basis, Channel: "DPAT", TS: f.fake.writes[0].ts, Listed: 1}
			for _, event := range f.st.digestAttempts {
				var got flow.SlackDigestSent
				if err := json.Unmarshal(event.Data, &got); err != nil || got != want || event.ID != basis.RequestID()+"/0" {
					t.Fatalf("changed pending receipt: %s %+v (%v)", event.ID, got, err)
				}
			}
			f.restart()
			var receipts int
			for _, event := range f.eng.EventsAfter(0, 0) {
				if event.Type == flow.EvSlackDigestSent {
					receipts++
				}
			}
			if receipts != 1 {
				t.Fatalf("expected exactly one durable digest receipt, got %d", receipts)
			}
			if due := f.eng.DueSlackDigests(); (fault == "reject" && (len(due) != 1 || due[0] != wantKey)) || (fault != "reject" && len(due) != 0) {
				t.Fatalf("replay lost the current basis: %+v", due)
			}
		})
	}
}

func TestSlackDigestMessageBounds(t *testing.T) {
	board, _ := url.Parse("https://board.example.com/a%7Cb/")
	for _, test := range []struct {
		name, preview string
		size          int
		lineLimit     bool
	}{
		{"line only", "short", 23, true},
		{"byte only", strings.Repeat("<&>界", 120), 10, false},
		{"both", strings.Repeat("<&>界\n<!here>", 140), 55, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			asks := make([]flow.SlackAsk, test.size)
			for index := range asks {
				asks[index] = flow.SlackAsk{Ref: fmt.Sprintf("ACME-%03d", index), Title: "one\ntitle", Ask: flow.AskDecide, Question: test.preview}
			}
			text, listed := digestMessage(board, asks)
			if len(text) > digestByteBudget || !utf8.ValidString(text) || listed <= 0 || listed > flow.SlackDigestMaxLines || listed >= test.size ||
				strings.Count(text, "\n• ") != listed || !strings.Contains(text, fmt.Sprintf("\nand %d more\n", test.size-listed)) ||
				!strings.HasSuffix(text, "<https://board.example.com/a%7Cb/|Open on the board>") || strings.Contains(text, "<!here>") {
				t.Fatalf("invalid digest bounds: %d bytes, %d listed", len(text), listed)
			}
			if test.lineLimit != (listed == flow.SlackDigestMaxLines) || (!test.lineLimit && !strings.Contains(text, "&lt;&amp;&gt;界")) {
				t.Fatalf("wrong bound or unsafe escaping: %d listed", listed)
			}
			for index := range asks {
				if strings.Contains(text, asks[index].Ref) != (index < listed) {
					t.Fatalf("did not keep exactly the oldest prefix: row %d, listed %d", index, listed)
				}
			}
		})
	}
	for _, unsafe := range []string{"javascript:alert(1)", "https://user@board.example.com/", "https://board.example.com/" + strings.Repeat("x", digestByteBudget)} {
		board, _ := url.Parse(unsafe)
		if text, listed := digestMessage(board, []flow.SlackAsk{{ItemID: "I1", Ask: flow.AskDecide}}); text != "" || listed != 0 {
			t.Fatal("invalid framing or link accepted")
		}
	}
}

func TestSlackDigestReceiptSizeIndependentOfInbox(t *testing.T) {
	var sizes []int
	for _, size := range []int{1, 1000} {
		f := newAskFixture(t)
		basis := f.digest(digestTestPerson, "1h")
		for index := range size {
			f.digestAsk("I1", fmt.Sprintf("ask %d", index), "")
		}
		f.now = f.now.Add(time.Hour)
		f.deliver()
		events := f.eng.EventsAfter(0, 0)
		var found int
		for _, ev := range events {
			switch ev.Type {
			case flow.EvSlackAskMessage, flow.EvWaitsNotified:
				t.Fatalf("unexpected digest side-effect: %+v", ev)
			case flow.EvSlackDigestSent:
				found++
				var fields map[string]json.RawMessage
				var receipt flow.SlackDigestSent
				if json.Unmarshal(ev.Data, &fields) != nil || json.Unmarshal(ev.Data, &receipt) != nil || len(fields) != 6 ||
					receipt.Listed != min(size, flow.SlackDigestMaxLines) || receipt.More != size-receipt.Listed ||
					receipt.SlackDigestKey != basis || receipt.Channel != "DPAT" || receipt.TS != "123.000001" {
					t.Fatalf("unexpected receipt: %s", ev.Data)
				}
				for _, key := range []string{"person", "basis_seq", "channel", "ts", "listed", "more"} {
					if fields[key] == nil {
						t.Fatalf("receipt omitted %s: %s", key, ev.Data)
					}
				}
				sizes = append(sizes, len(ev.Data))
			}
		}
		if found != 1 || f.fake.calls["chat.postMessage"] != 1 {
			t.Fatalf("expected one digest receipt and message for %d asks: %+v", size, f.fake.calls)
		}
	}
	if sizes[1]-sizes[0] != 3 {
		t.Fatalf("receipt grew by more than the width of the counts: %v", sizes)
	}
}
