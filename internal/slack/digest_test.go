package slack

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/store"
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
	f.digestAsk("I1", "move the individual receipt", "")
	f.deliver()
	individual := append([]askWrite(nil), f.fake.writes...)
	if len(individual) != 3 {
		t.Fatalf("expected three individual messages: %+v", individual)
	}
	f.digest(digestTestPerson, "1h")
	f.digest("sam@example.com", "1h")
	f.digest("denied@example.com", "1h")
	f.now = f.now.Add(time.Minute)
	f.digestAsk("I2", "second question", "")
	f.digestAsk("I1", "separate eligible inbox", "sam@example.com")
	f.digestAsk("I1", "separate denied inbox", "denied@example.com")
	if counts := f.deliver(); len(f.fake.writes) != 3 || len(counts.Skipped) != 0 {
		t.Fatalf("digest got per-ask posts or skips: %+v", counts)
	}
	f.now = f.now.Add(59*time.Minute - time.Nanosecond)
	f.deliver()
	if len(f.fake.writes) != 3 {
		t.Fatal("sent before due")
	}
	f.now = f.now.Add(time.Nanosecond)
	if counts := f.deliver(); counts.Posted != 2 || len(counts.Skipped) != 0 || len(f.fake.writes) != 5 {
		t.Fatalf("expected two separate digests and no denied skips: %+v, %+v", counts, f.fake.writes)
	}
	heading := "Metronome asks waiting for you:\n"
	footer := "<" + f.cfg.BoardURL + "|Open on the board>"
	wantDigests := map[string]string{
		"DPAT": heading + "• TEAM-1 — Other stream (decide): first question\n" +
			"• TEAM-1 — Other stream (decide): keep the individual receipt open\n" +
			"• ACME-1 — Export (decide): move the individual receipt\n" +
			"• TEAM-1 — Other stream (decide): second question\n" + footer,
		"DSAM": heading + "• ACME-1 — Export (decide): separate eligible inbox\n" + footer,
	}
	for _, digest := range f.fake.writes[3:] {
		if digest.text != wantDigests[digest.channel] || digest.method != "chat.postMessage" {
			t.Fatalf("unexpected workstream inbox: %+v", digest)
		}
		delete(wantDigests, digest.channel)
	}
	f.must(f.eng.ResolveFlag(ctx, digestTestPerson, "", old, "private answer"))
	f.must(f.eng.SetOwner(ctx, "operator", "", "I1", "sam@example.com"))
	f.deliver()
	if len(f.fake.writes) != 7 {
		t.Fatalf("expected two individual edits and no digest edits: %+v", f.fake.writes)
	}
	wantEdits := map[string]string{}
	for _, message := range individual {
		switch {
		case strings.Contains(message.text, "first question"):
			wantEdits[message.ts] = "Answered by pat@example.com"
		case strings.Contains(message.text, "move the individual receipt"):
			wantEdits[message.ts] = "Moved to sam@example.com"
		}
	}
	for _, edit := range f.fake.writes[5:] {
		if fragment := wantEdits[edit.ts]; fragment == "" || !strings.Contains(edit.text, fragment) ||
			edit.method != "chat.update" || edit.channel != "DPAT" || strings.Contains(edit.text, "private answer") {
			t.Fatalf("unexpected individual edit: %+v", edit)
		}
		delete(wantEdits, edit.ts)
	}
	f.digestAsk("I2", "individual span kept open", "")
	f.mode(digestTestPerson, "each")
	f.deliver()
	if f.fake.calls["chat.postMessage"] != 7 || f.fake.calls["chat.update"] != 2 || len(f.fake.writes) != 9 {
		t.Fatalf("return to each did not post only the unreceipted asks: %+v", f.fake.writes)
	}
	wantPosts := []string{"second question", "individual span kept open"}
	for index, message := range f.fake.writes[7:] {
		if message.channel != "DPAT" || !strings.Contains(message.text, wantPosts[index]) {
			t.Fatalf("unexpected individual post after switching to each: %+v", message)
		}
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

func TestSlackDigestExpiryDoesNotEditOrRemind(t *testing.T) {
	f := newAskFixture(t)
	basis := f.digest(digestTestPerson, "1h")
	f.raise("")
	expires := f.now.Add(f.eng.Config().AskTimeout)
	f.now = expires.Add(-time.Minute)
	if counts := f.deliver(); counts.Posted != 1 || len(f.fake.writes) != 1 || !f.eng.Seen(basis.RequestID()) {
		t.Fatalf("expected a digest before the ask expired: %+v, %+v", counts, f.fake.writes)
	}
	f.now = expires
	f.must(f.eng.Tick(t.Context()))
	for _, advance := range []time.Duration{0, time.Minute, time.Hour} {
		f.now = expires.Add(advance)
		if counts := f.deliver(); counts.Posted != 0 || counts.Updated != 0 || len(f.fake.writes) != 1 {
			t.Fatalf("the expired ask caused a new Slack write: %+v, %+v", counts, f.fake.writes)
		}
	}
}

func TestSlackDigestEmptyInboxWithPriorSlackTraffic(t *testing.T) {
	f := newAskFixture(t)
	ctx := t.Context()
	old := f.digestAsk("I1", "previously delivered ask", "")
	if counts := f.deliver(); counts.Posted != 1 || len(f.fake.writes) != 1 || f.fake.writes[0].channel != "DPAT" {
		t.Fatalf("missing prior Pat post: %+v, %+v", counts, f.fake.writes)
	}
	f.must(f.eng.ResolveFlag(ctx, digestTestPerson, "", old, "private answer"))
	f.deliver()

	pat := f.digest(digestTestPerson, "1h")
	sam := f.digest("sam@example.com", "1h")
	f.digestAsk("I1", "Sam's open ask", sam.Person)
	f.now = f.now.Add(time.Hour)
	before := len(f.fake.writes)
	counts := f.deliver()
	if writes := f.fake.writes[before:]; counts.Posted != 1 || len(writes) != 1 || writes[0].channel != "DSAM" ||
		!f.eng.Seen(sam.RequestID()) || f.eng.Seen(pat.RequestID()) {
		t.Fatalf("only Sam should get a message and receipt this round: %+v, %+v", counts, writes)
	}

	closed := f.digestAsk("I1", "closed while opening DM", "")
	f.fake.hook = func(method string) {
		if method == "conversations.open" {
			f.must(f.eng.ResolveFlag(ctx, digestTestPerson, "", closed, "private answer"))
		}
	}
	before = len(f.fake.writes)
	openCalls := f.fake.calls["conversations.open"]
	if counts := f.deliver(); f.fake.calls["conversations.open"] != openCalls+1 || counts.Posted != 0 ||
		len(f.fake.writes) != before || f.eng.Seen(pat.RequestID()) {
		t.Fatalf("Pat's emptied inbox should not post or record a receipt: %+v, %+v", counts, f.fake.writes[before:])
	}
	f.fake.hook = nil

	f.must(f.eng.CreateWorkstream(ctx, "operator", "", "team", flow.PartialLimits{}))
	f.must(f.eng.SyncBacklog(ctx, "operator", "", "team", []flow.BacklogItem{{Ref: "TEAM-1", Title: "Other stream", Owner: pat.Person}}))
	f.digestAsk("I2", "Pat's newly open ask", "")
	counts = f.deliver()
	if writes := f.fake.writes[before:]; counts.Posted != 1 || len(writes) != 1 || writes[0].channel != "DPAT" ||
		!strings.Contains(writes[0].text, "Pat's newly open ask") || strings.Contains(writes[0].text, "closed while opening DM") ||
		!f.eng.Seen(pat.RequestID()) {
		t.Fatalf("Pat should post the new ask against the original due basis: %+v, %+v", counts, writes)
	}
	before = len(f.fake.writes)
	if counts := f.deliver(); counts.Posted != 0 || len(f.fake.writes) != before {
		t.Fatalf("digest repeated before the next interval: %+v, %+v", counts, f.fake.writes[before:])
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

func TestSlackDigestRechecksInboxBeforePost(t *testing.T) {
	t.Run("ask expires after the rendered snapshot", func(t *testing.T) {
		f := newAskFixture(t)
		basis := f.digest(digestTestPerson, "1h")
		f.raise("")
		expires := f.now.Add(f.eng.Config().AskTimeout)
		f.now = expires.Add(-time.Nanosecond)
		var opened bool
		checks := 0
		eng, err := flow.NewEngine(t.Context(), f.eng.Config(), f.st, func() time.Time {
			if opened {
				checks++
				if checks > 1 {
					return expires
				}
			}
			return f.now
		})
		if err != nil {
			t.Fatal(err)
		}
		f.eng = eng
		f.fake.hook = func(method string) {
			if method == "conversations.open" {
				opened = true
			}
		}
		if counts := f.deliver(); !opened || checks < 2 || counts.Posted != 0 || f.fake.calls["chat.postMessage"] != 0 || f.eng.Seen(basis.RequestID()) {
			t.Fatalf("expired snapshot posted or changed the basis: opened=%v checks=%d counts=%+v", opened, checks, counts)
		}
	})
	t.Run("inbox emptied during lookup", func(t *testing.T) {
		f := newAskFixture(t)
		f.digest(digestTestPerson, "1h")
		flag := f.digestAsk("I1", "closed during lookup", "")
		f.now = f.now.Add(time.Hour)
		f.fake.hook = func(method string) {
			if method == "users.lookupByEmail" {
				f.must(f.eng.ResolveFlag(t.Context(), digestTestPerson, "", flag, "private answer"))
			}
		}
		counts := f.deliver()
		if f.fake.calls["users.lookupByEmail"] != 1 || f.fake.calls["conversations.open"] != 0 || f.fake.calls["chat.postMessage"] != 0 || counts.Posted != 0 {
			t.Fatalf("empty inbox should stop delivery after lookup: %+v, %v", counts, f.fake.calls)
		}
		f.fake.hook = nil
		f.digestAsk("I1", "eligible without another wait", "")
		if counts := f.deliver(); counts.Posted != 1 {
			t.Fatalf("empty inbox advanced the digest schedule: %+v", counts)
		}
	})

	t.Run("inbox replaced during DM open", func(t *testing.T) {
		f := newAskFixture(t)
		basis := f.digest(digestTestPerson, "1h")
		flag := f.digestAsk("I1", "closed during DM open", "")
		f.now = f.now.Add(time.Hour)
		f.fake.hook = func(method string) {
			if method == "conversations.open" {
				f.must(f.eng.ResolveFlag(t.Context(), digestTestPerson, "", flag, "private answer"))
				f.digestAsk("I1", "newly opened ask", "")
				f.digestAsk("I1", "another newly opened ask", "")
			}
		}
		counts := f.deliver()
		if counts.Posted != 1 || len(f.fake.writes) != 1 {
			t.Fatalf("expected one digest for the refreshed inbox: %+v, %+v", counts, f.fake.writes)
		}
		text := f.fake.writes[0].text
		if strings.Contains(text, "closed during DM open") || strings.Contains(text, "private answer") ||
			!strings.Contains(text, "newly opened ask") || !strings.Contains(text, "another newly opened ask") {
			t.Fatalf("digest did not reflect the refreshed inbox: %q", text)
		}
		events := f.eng.EventsAfter(0, 0)
		event := events[len(events)-1]
		var receipt flow.SlackDigestSent
		if event.Type != flow.EvSlackDigestSent || json.Unmarshal(event.Data, &receipt) != nil ||
			receipt.SlackDigestKey != basis || receipt.Listed != 2 || receipt.More != 0 {
			t.Fatalf("receipt did not count the refreshed inbox: %+v", event)
		}
	})
}

func TestSlackDigestPendingRetriesOnlyOriginalReceipt(t *testing.T) {
	for _, fault := range []string{"reject", "lost ack", "lost ack and read"} {
		t.Run(fault, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "events.db")
			storage, err := store.OpenSQLite(t.Context(), path)
			if err != nil {
				t.Fatal(err)
			}
			defer storage.Close()
			f := newAskFixtureWithStore(t, storage)
			basis := f.digest(digestTestPerson, "1h")
			f.digestAsk("I1", "open ask", "")
			f.st.digestFault = fault
			f.now = f.now.Add(time.Hour)
			before, watch := f.eng.LastSeq(), f.eng.Changed()
			counts := f.deliver()
			wantPending := 1
			if fault == "lost ack" {
				wantPending = 0
			}
			if counts.Posted != 1 || counts.Pending != wantPending {
				t.Fatalf("unexpected initial round: %+v", counts)
			}
			if wantPending != 0 && (f.eng.LastSeq() != before || f.eng.Changed() != watch) {
				t.Fatal("unconfirmed receipt advanced the projection")
			}
			var wantKey flow.SlackDigestKey
			if fault == "reject" {
				wantKey = f.digest(digestTestPerson, "4h")
				before, watch = f.eng.LastSeq(), f.eng.Changed()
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
			if seq := f.eng.LastSeq(); seq != before+1 {
				t.Fatalf("expected exactly one projection advance: before=%d after=%d", before, seq)
			}
			select {
			case <-watch:
			default:
				t.Fatal("confirmed receipt did not notify watchers")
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
			watch = f.eng.Changed()
			if result := f.must(f.eng.RecordSlackDigestSent(t.Context(), want)); !result.Duplicate || f.eng.Changed() != watch {
				t.Fatal("an acknowledged receipt retry projected or notified again")
			}
			if err := storage.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := store.OpenSQLite(t.Context(), path)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			f.st.Store = reopened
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

func TestSlackDigestPendingReceiptRecoversWhileOff(t *testing.T) {
	for _, test := range []struct {
		name         string
		fromExpiry   time.Duration
		wantPrevious int
	}{
		{name: "before answer expiry", fromExpiry: -time.Nanosecond, wantPrevious: 1},
		{name: "at answer expiry"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "events.db")
			storage, err := store.OpenSQLite(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			defer storage.Close()
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			exec := func(statement string) {
				t.Helper()
				if _, err := db.ExecContext(ctx, statement); err != nil {
					t.Fatal(err)
				}
			}
			f := newAskFixtureWithStore(t, storage)
			basis := f.digest(digestTestPerson, "1h")
			closed := f.digestAsk("I1", "Close before receipt recovery", "")
			f.raise("")
			expires := f.now.Add(f.eng.Config().AskTimeout)
			exec(`CREATE TRIGGER reject_digest BEFORE INSERT ON events WHEN NEW.type = 'slack_digest_sent'
				BEGIN SELECT RAISE(ABORT, 'test digest rejection'); END`)
			f.now = f.now.Add(time.Hour)
			if counts := f.deliver(); counts.Posted != 1 || counts.Pending != 1 || len(f.fake.writes) != 1 {
				t.Fatalf("expected one digest with pending receipt: %+v, %v", counts, f.fake.writes)
			}
			f.must(f.eng.ResolveFlag(ctx, digestTestPerson, "", closed, "Resolved"))
			f.mode(digestTestPerson, "off")
			f.now = f.now.Add(2 * time.Hour)
			if counts := f.deliver(); counts.Pending != 1 || counts.Skipped["off"] != 1 || len(f.fake.writes) != 1 || f.eng.Seen(basis.RequestID()) {
				t.Fatalf("receipt did not stay pending while off: %+v, %v", counts, f.fake.writes)
			}
			exec(`DROP TRIGGER reject_digest`)
			if counts := f.deliver(); counts.Pending != 0 || counts.Skipped["off"] != 1 || len(f.fake.writes) != 1 || !f.eng.Seen(basis.RequestID()) {
				t.Fatalf("receipt did not recover without reposting while off: %+v, %v", counts, f.fake.writes)
			}
			want := flow.SlackDigestSent{SlackDigestKey: basis, Channel: "DPAT", TS: f.fake.writes[0].ts, Listed: 2}
			for _, attempt := range f.st.digestAttempts {
				var receipt flow.SlackDigestSent
				if err := json.Unmarshal(attempt.Data, &receipt); err != nil || receipt != want || attempt.ID != basis.RequestID()+"/0" {
					t.Fatalf("retry changed the original receipt: %+v (%v)", attempt, err)
				}
			}
			f.restart()
			var receipts int
			for _, event := range f.eng.EventsAfter(0, 0) {
				if event.Type != flow.EvSlackDigestSent {
					continue
				}
				receipts++
				var receipt flow.SlackDigestSent
				if err := json.Unmarshal(event.Data, &receipt); err != nil || receipt != want || event.ID != basis.RequestID()+"/0" {
					t.Fatalf("replayed a different receipt: %+v (%v)", event, err)
				}
			}
			if receipts != 1 {
				t.Fatalf("expected one durable digest receipt, got %d", receipts)
			}
			f.now = expires.Add(test.fromExpiry)
			if counts := f.deliver(); counts.Skipped["off"] != test.wantPrevious || len(f.fake.writes) != 1 || len(f.eng.DueSlackDigests()) != 0 {
				t.Fatalf("replayed receipt reactivated delivery while off: %+v, %v", counts, f.fake.writes)
			}
			f.mode(digestTestPerson, "each")
			f.must(f.eng.RaiseFlag(ctx, "bot", "", flow.Subject{Kind: flow.SubjectItem, ID: "I1"}, flow.AskAnswer, "Fresh answer", ""))
			wantPosts := 1 + test.wantPrevious
			if counts := f.deliver(); counts.Posted != wantPosts || len(f.fake.writes) != 1+wantPosts {
				t.Fatalf("each sent the wrong number of eligible asks: %+v, %v", counts, f.fake.writes)
			}
			var individualText string
			for _, write := range f.fake.writes[1:] {
				individualText += write.text
			}
			if strings.Count(individualText, "Fresh answer") != 1 || strings.Count(individualText, "Tell me") != test.wantPrevious || strings.Contains(individualText, "Close before receipt recovery") {
				t.Fatalf("each sent the wrong asks: %s", individualText)
			}
			if counts := f.deliver(); counts.Posted != 0 || len(f.fake.writes) != 1+wantPosts {
				t.Fatalf("next round repeated a post: %+v, %v", counts, f.fake.writes)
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

func TestSlackDigestDeliveryStopsAtByteBudget(t *testing.T) {
	f := newAskFixture(t)
	f.digest(digestTestPerson, "1h")
	const inboxSize = 55
	for index := range inboxSize {
		f.digestAsk("I1", fmt.Sprintf("row-%02d %s", index, strings.Repeat("<&>界", 100)), "")
		f.now = f.now.Add(time.Second)
	}
	f.now = f.now.Add(time.Hour)
	if counts := f.deliver(); counts.Posted != 1 || len(f.fake.writes) != 1 {
		t.Fatalf("expected one digest for the large inbox: %+v, %+v", counts, f.fake.writes)
	}
	message := f.fake.writes[0]
	text := message.text
	listed := strings.Count(text, "\n• ")
	footer := "<" + f.cfg.BoardURL + "|Open on the board>"
	if message.channel != "DPAT" || message.method != "chat.postMessage" || len(text) > digestByteBudget ||
		!utf8.ValidString(text) || listed < 1 || listed >= flow.SlackDigestMaxLines ||
		!strings.HasSuffix(text, fmt.Sprintf("\nand %d more\n%s", inboxSize-listed, footer)) ||
		!strings.Contains(text, "&lt;&amp;&gt;界") || strings.Contains(text, "<&>界") {
		t.Fatalf("invalid bounded Slack message: %d bytes, %d rows, %q", len(text), listed, text)
	}
	lines := strings.Split(text, "\n")
	for index, line := range lines[1 : listed+1] {
		if !strings.HasPrefix(line, fmt.Sprintf("• ACME-1 — Export (decide): row-%02d ", index)) {
			t.Fatalf("wrong row %d in oldest-first prefix: %q", index, line)
		}
	}
	if len(text)+len(lines[1])+1 <= digestByteBudget {
		t.Fatal("another same-width row would fit within the byte budget")
	}
}

func TestSlackDigestReceiptSizeIndependentOfInbox(t *testing.T) {
	var sizes []int
	for _, size := range []int{1, 1000} {
		storage, err := store.OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "events.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer storage.Close()
		f := newAskFixtureWithStore(t, storage)
		basis := f.digest(digestTestPerson, "1h")
		for index := range size {
			f.digestAsk("I1", fmt.Sprintf("ask %d", index), "")
		}
		f.now = f.now.Add(time.Hour)
		f.deliver()
		events, err := storage.Load(t.Context())
		if err != nil {
			t.Fatal(err)
		}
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
