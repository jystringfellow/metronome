package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestPublishCommentLifecycle(t *testing.T) {
	for _, project := range []Project{{}, {Owner: "acme", Number: 3}} {
		t.Run(fmt.Sprint(project), func(t *testing.T) {
			comments := []map[string]any{{"id": 1, "body": "/metronome claim a", "user": map[string]string{"login": "other"}}}
			var posted []string
			failRead, failWrite := false, false
			gh := GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
				switch {
				case slices.Equal(args, []string{"api", "repos/acme/app/issues/1"}):
					return []byte(`{"number":1,"state":"closed"}`), nil
				case slices.Equal(args, []string{"api", "--paginate", "repos/acme/app/issues/1/comments?per_page=100"}):
					if failRead {
						return nil, errors.New("read failed")
					}
					return json.Marshal(comments)
				case len(args) == 4 && args[1] == "repos/acme/app/issues/1/comments" && args[2] == "-f":
					if failWrite {
						return nil, errors.New("write failed")
					}
					body := strings.TrimPrefix(args[3], "body=")
					posted = append(posted, body)
					comments = append(comments, map[string]any{"id": len(comments) + 1, "body": body, "user": map[string]string{"login": "pat"}})
					return []byte(`{"user":{"login":"pat"}}`), nil
				default:
					t.Fatalf("unexpected gh call (comment mode must not mutate issue/project): %q", args)
					return nil, nil
				}
			}}
			publish := func(transition string) error {
				record, _ := json.Marshal(flow.Transition{Seq: 1, ItemID: "I1", Ref: "acme/app#1", Transition: transition})
				return gh.Publish(t.Context(), PublishOptions{Project: project, Claim: "comment", Instance: "a", Assignee: "pat"}, bytes.NewReader(record), io.Discard, io.Discard)
			}
			for _, transition := range []string{"claimed", "claimed", "adopted", "claim_released", "claim_released", "claimed", "done", "claimed", "dropped", "adopted"} {
				if err := publish(transition); err != nil {
					t.Fatal(transition, err)
				}
			}
			want := []string{"/metronome claim a", "/metronome unclaim a", "/metronome claim a", "/metronome unclaim a", "/metronome claim a", "/metronome unclaim a", "/metronome claim a"}
			if !slices.Equal(posted, want) {
				t.Fatal(posted)
			}
			failRead = true
			if err := publish("done"); err == nil {
				t.Fatal("read failure acknowledged")
			}
			failRead = false
			failWrite = true
			if err := publish("done"); err == nil {
				t.Fatal("write failure acknowledged")
			}
			failWrite = false
			if err := publish("done"); err != nil {
				t.Fatal(err)
			}
			claimsData, _ := json.Marshal(comments)
			claims, err := parseCommentClaims(claimsData)
			if err != nil || len(claims) != 1 || claims[0].Author != "other" {
				t.Fatal(claims, err)
			}
		})
	}
}

func TestCommentPublisherLegacyRefs(t *testing.T) {
	for _, tc := range []struct {
		data, ref, repo string
		want, wantErr   bool
	}{
		{`[{"number":1,"body":"Metronome: MET-1","labels":[{"name":"metronome"}]}]`, "MET-1", "acme/app", true, false},
		{`[{"number":1,"body":"Metronome: MET-1","labels":[{"name":"metronome"}]}][{"number":2,"body":"Metronome: MET-1","labels":[{"name":"metronome"}]}]`, "MET-1", "acme/app", false, false},
		{`[{"number":1,"body":"Metronome: MET-2"}]`, "MET-1", "acme/app", false, false},
		{`[{"number":1,"body":"Metronome: MET-1","pull_request":{}}]`, "MET-1", "acme/app", false, false},
		{`null`, "MET-1", "acme/app", false, true},
		{`[]`, "MET-1", "", false, true},
		{`[]`, "other/app#1", "acme/app", false, true},
	} {
		t.Run(tc.data+tc.ref+tc.repo, func(t *testing.T) {
			gh := GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
				if !slices.Equal(args, []string{"api", "--paginate", "repos/acme/app/issues?state=all&per_page=100&labels=metronome"}) {
					t.Fatal(args)
				}
				return []byte(tc.data), nil
			}}
			issue, err := gh.resolveCommentIssue(t.Context(), PublishOptions{Repo: tc.repo}, tc.ref)
			if (err != nil) != tc.wantErr || (issue != nil) != tc.want || tc.want && issue.Number != 1 {
				t.Fatal(issue, err)
			}
		})
	}
}

func TestCommentPublisherProjectRefWithoutStatusField(t *testing.T) {
	const projectPage = `{"data":{"repositoryOwner":{"projectV2":{"items":{"pageInfo":{"hasNextPage":false},"nodes":[{"content":{"__typename":"Issue","number":1,"body":"Metronome: MET-1","repository":{"nameWithOwner":"acme/app"}}}]}}}}}`
	for _, page := range []string{projectPage, `{"data":{"repositoryOwner":null}}`, strings.Replace(projectPage, `"hasNextPage":false`, `"hasNextPage":true`, 1)} {
		gh := GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
			if args[1] != "graphql" || !strings.Contains(strings.Join(args, " "), "owner=acme") || strings.Contains(strings.Join(args, " "), "SingleSelect") || strings.Contains(strings.Join(args, " "), "field=") {
				t.Fatal(args)
			}
			return []byte(page), nil
		}}
		issue, err := gh.resolveCommentIssue(t.Context(), PublishOptions{Project: Project{Owner: "acme", Number: 3}}, "MET-1")
		if page == projectPage {
			if err != nil || issue == nil || issue.ref() != "acme/app#1" {
				t.Fatal(issue, err)
			}
		} else if err == nil {
			t.Fatal("accepted incomplete project")
		}
	}
}

func TestCommentPublisherLoginAndBatchSnapshot(t *testing.T) {
	users, reads, writes := 0, 0, 0
	gh := GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
		switch {
		case args[1] == "user":
			users++
			return []byte("pat"), nil
		case args[1] == "repos/acme/app/issues/1":
			return []byte(`{"number":1,"state":"open"}`), nil
		case args[1] == "--paginate":
			reads++
			return []byte(`[]`), nil
		case args[1] == "repos/acme/app/issues/1/comments":
			writes++
			return []byte(`{"user":{"login":"pat"}}`), nil
		default:
			t.Fatal(args)
			return nil, nil
		}
	}}
	var input bytes.Buffer
	for index, kind := range []string{"claimed", "adopted", "claim_released", "claimed", "done"} {
		if err := json.NewEncoder(&input).Encode(flow.Transition{Seq: int64(index + 1), ItemID: "I1", Ref: "acme/app#1", Transition: kind}); err != nil {
			t.Fatal(err)
		}
	}
	if err := gh.Publish(t.Context(), PublishOptions{Claim: "comment", Instance: "a"}, &input, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if users != 1 || reads != 1 || writes != 4 {
		t.Fatal(users, reads, writes)
	}
}

func TestCommentPublisherSkipsDirectPRAndContinues(t *testing.T) {
	options := publisherOptions(t)
	options.Claim, options.Repo = "comment", "acme/app"
	direct := `{"seq":1,"item_id":"I2","ref":"acme/app#12","transition":"adopted","pr":{"repo":"acme/app","number":12}}` + "\n"
	issue := `{"seq":2,"item_id":"I1","ref":"acme/app#7","transition":"claimed"}` + "\n"
	gh, check := exchanges(t, []ghExchange{
		{args: []string{"api", "repos/acme/app/issues/12"}, response: `{"number":12,"state":"open","pull_request":{}}`},
		{args: []string{"api", "repos/acme/app/issues/7"}, response: `{"number":7,"state":"open"}`},
		{args: []string{"api", "--paginate", "repos/acme/app/issues/7/comments?per_page=100"}, response: `[]`},
		claimCommentCall("/metronome claim laptop-a"),
	})
	var notes bytes.Buffer
	if err := gh.Publish(t.Context(), options, strings.NewReader(direct+issue), io.Discard, &notes); err != nil {
		t.Fatal(err)
	}
	check()
	state, err := loadPublishState(options.StateFile)
	if err != nil || state.Seq != 2 || !strings.Contains(notes.String(), "acme/app#12: pull request, not a source issue; skipped") {
		t.Fatal(state, err, notes.String())
	}
	// A later closed PR is skipped too, and cannot block subsequent rounds.
	gh, check = exchanges(t, []ghExchange{{args: []string{"api", "repos/acme/app/issues/12"}, response: `{"number":12,"state":"closed","pull_request":{}}`}})
	if err := gh.Publish(t.Context(), options, strings.NewReader(`{"seq":3,"item_id":"I2","ref":"acme/app#12","transition":"done"}`), io.Discard, &notes); err != nil {
		t.Fatal(err)
	}
	check()
	state, err = loadPublishState(options.StateFile)
	if err != nil || state.Seq != 3 {
		t.Fatal(state, err)
	}
	gh, check = exchanges(t, nil)
	if err := gh.Publish(t.Context(), options, strings.NewReader(`{"seq":4,"item_id":"I3","ref":"other/app#12","transition":"claimed"}`), io.Discard, io.Discard); err == nil {
		t.Fatal("cross-repository ref accepted")
	}
	// An empty PR payload has no effect and needs no issue resolution.
	if err := gh.Publish(t.Context(), options, strings.NewReader(`{"seq":4,"item_id":"I3","ref":"opaque","transition":"submitted","pr":{}}`), io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	check()
}

func TestCommentPublisherPersistedRetry(t *testing.T) {
	for _, failure := range []string{"claim read", "claim write", "link read after claim"} {
		t.Run(failure, func(t *testing.T) {
			options := publisherOptions(t)
			options.Claim, options.Repo = "comment", "acme/app"
			seed := publishState{Seq: 10, Completed: []string{"I2//ready"}, Issues: map[string]*publishedIssue{}}
			if err := savePublishState(options.StateFile, seed); err != nil {
				t.Fatal(err)
			}
			const record = `{"seq":11,"item_id":"I1","slice_id":"I1.1","ref":"acme/app#7","transition":"claimed","pr":{"repo":"acme/app","number":12}}`
			issueRead := ghExchange{args: []string{"api", "repos/acme/app/issues/7"}, response: `{"number":7,"state":"open"}`}
			claimRead := ghExchange{args: []string{"api", "--paginate", "repos/acme/app/issues/7/comments?per_page=100"}, response: `[]`}
			claimWrite := claimCommentCall("/metronome claim laptop-a")
			linkRead := ghExchange{args: []string{"api", "--paginate", "repos/acme/app/issues/7/comments"}, response: `[]`}
			calls := []ghExchange{issueRead, claimRead}
			switch failure {
			case "claim read":
				calls[1].err = errors.New("claim read failed")
			case "claim write":
				claimWrite.err = errors.New("claim write failed")
				calls = append(calls, claimWrite)
			case "link read after claim":
				linkRead.err = errors.New("link read failed")
				calls = append(calls, claimWrite, linkRead)
			}
			gh, check := exchanges(t, calls)
			if err := gh.Publish(t.Context(), options, strings.NewReader(record), io.Discard, io.Discard); err == nil {
				t.Fatal("failed transition acknowledged")
			}
			check()
			state, err := loadPublishState(options.StateFile)
			if err != nil || state.Seq != seed.Seq || !slices.Equal(state.Completed, seed.Completed) {
				t.Fatal("failed transition advanced persisted state", state, err)
			}
			calls = []ghExchange{issueRead, claimRead}
			if failure == "link read after claim" {
				// The claim write succeeded remotely before the later read failed.
				calls[1].response = `[{"id":1,"body":"/metronome claim laptop-a","user":{"login":"pat"}}]`
			} else {
				claimWrite.err = nil
				calls = append(calls, claimWrite)
			}
			linkRead.err = nil
			calls = append(calls, linkRead, apiCall("repos/acme/app/issues/7/comments", "-f", "body=Metronome slice I1.1: https://github.com/acme/app/pull/12\n\n<!-- metronome:pr acme/app#12 -->"))
			gh, check = exchanges(t, calls)
			if err := gh.Publish(t.Context(), options, strings.NewReader(record), io.Discard, io.Discard); err != nil {
				t.Fatal(err)
			}
			check()
			state, err = loadPublishState(options.StateFile)
			if err != nil || state.Seq != 11 || !slices.Equal(state.Completed, []string{"I1/I1.1/claimed"}) || !slices.Equal(state.Issues["acme/app#7"].Linked, []string{"acme/app#12"}) {
				t.Fatal(state, err)
			}
			// Replaying the acknowledged record performs no GitHub calls.
			gh, check = exchanges(t, nil)
			if err := gh.Publish(t.Context(), options, strings.NewReader(record), io.Discard, io.Discard); err != nil {
				t.Fatal(err)
			}
			check()
		})
	}
}

func TestCommentPublisherRetryAfterStateSaveFailure(t *testing.T) {
	options := publisherOptions(t)
	options.Claim = "comment"
	issueRead := ghExchange{args: []string{"api", "repos/acme/app/issues/7"}, response: `{"number":7,"state":"open"}`}
	claimRead := ghExchange{args: []string{"api", "--paginate", "repos/acme/app/issues/7/comments?per_page=100"}, response: `[]`}
	gh, check := exchanges(t, []ghExchange{issueRead, claimRead, claimCommentCall("/metronome claim laptop-a")})
	run := gh.Run
	gh.Run = func(ctx context.Context, args ...string) ([]byte, error) {
		data, err := run(ctx, args...)
		if len(args) == 4 && args[1] == "repos/acme/app/issues/7/comments" {
			// Make atomic state replacement fail after the remote post has succeeded.
			if err := os.Remove(options.StateFile); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(options.StateFile, 0700); err != nil {
				t.Fatal(err)
			}
		}
		return data, err
	}
	if err := gh.Publish(t.Context(), options, strings.NewReader(claimedRecord), io.Discard, io.Discard); err == nil {
		t.Fatal("state save failure ignored")
	}
	check()
	if err := os.Remove(options.StateFile); err != nil {
		t.Fatal(err)
	}
	if err := savePublishState(options.StateFile, publishState{}); err != nil {
		t.Fatal(err)
	}
	claimRead.response = `[{"id":1,"body":"/metronome claim laptop-a","user":{"login":"pat"}}]`
	gh, check = exchanges(t, []ghExchange{issueRead, claimRead})
	if err := gh.Publish(t.Context(), options, strings.NewReader(claimedRecord), io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	check()
	state, err := loadPublishState(options.StateFile)
	if err != nil || state.Seq != 1 || !slices.Equal(state.Completed, []string{"I1/I1.1/claimed"}) {
		t.Fatal(state, err)
	}
}

func TestCommentPublisherLaterPageRelease(t *testing.T) {
	options := publisherOptions(t)
	options.Claim = "comment"
	comments := make([]map[string]any, 100)
	for i := range comments {
		comments[i] = map[string]any{"id": i + 1, "body": "prose"}
	}
	comments[0] = map[string]any{"id": 1, "body": "/metronome claim laptop-a", "user": map[string]string{"login": "pat"}}
	first, err := json.Marshal(comments)
	if err != nil {
		t.Fatal(err)
	}
	gh, check := exchanges(t, []ghExchange{
		{args: []string{"api", "repos/acme/app/issues/7"}, response: `{"number":7,"state":"open"}`},
		{args: []string{"api", "--paginate", "repos/acme/app/issues/7/comments?per_page=100"}, response: string(first) + `[{"id":101,"body":"/metronome unclaim laptop-a","user":{"login":"PAT"}}]`},
		claimCommentCall("/metronome claim laptop-a"),
	})
	if err := gh.Publish(t.Context(), options, strings.NewReader(claimedRecord), io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	check()
}

func claimCommentCall(body string) ghExchange {
	return ghExchange{args: []string{"api", "repos/acme/app/issues/7/comments", "-f", "body=" + body}, response: `{"user":{"login":"pat"}}`}
}

func TestCommentPublisherLabelledSnapshotAndSkips(t *testing.T) {
	for _, label := range []string{"metronome", "work: ready & next"} {
		t.Run(label, func(t *testing.T) {
			options := publisherOptions(t)
			options.Claim, options.Repo, options.Label = "comment", "acme/app", label
			// The real closed issue still permits release. Unlabelled closed duplicates and PRs
			// cannot poison it, while two labelled duplicates remain unresolved.
			page := func(number int, ref string, labelled, pr bool) string {
				entry := map[string]any{"number": number, "body": "Metronome: " + ref, "state": "closed"}
				if labelled {
					entry["labels"] = []map[string]string{{"name": label}}
				}
				if pr {
					entry["pull_request"] = map[string]any{}
				}
				data, _ := json.Marshal([]any{entry})
				return string(data)
			}
			data := page(7, "MET-1", true, false) + page(8, "MET-1", false, false) + page(9, "MET-1", true, true) + page(10, "DUP", true, false) + page(11, "DUP", true, false)
			scans, writes := 0, 0
			held := false
			gh := GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
				switch {
				case slices.Equal(args, []string{"api", "--paginate", "repos/acme/app/issues?state=all&per_page=100&labels=" + url.QueryEscape(label)}):
					scans++
					return []byte(data), nil
				case slices.Equal(args, []string{"api", "--paginate", "repos/acme/app/issues/7/comments?per_page=100"}):
					if held {
						return []byte(`[{"id":1,"body":"/metronome claim laptop-a","user":{"login":"pat"}}]`), nil
					}
					return []byte(`[]`), nil
				case slices.Equal(args, []string{"api", "--paginate", "repos/acme/app/issues/7/comments"}):
					return []byte(`[]`), nil
				case len(args) == 4 && args[1] == "repos/acme/app/issues/7/comments":
					writes++
					if strings.HasPrefix(args[3], "body=/metronome claim ") {
						held = true
					}
					if strings.HasPrefix(args[3], "body=/metronome unclaim ") {
						held = false
					}
					return []byte(`{"user":{"login":"pat"}}`), nil
				default:
					t.Fatalf("unexpected call: %q", args)
					return nil, nil
				}
			}}
			const input = `{"seq":1,"item_id":"I1","ref":"MISSING","transition":"claimed"}
{"seq":2,"item_id":"I2","ref":"DUP","transition":"claim_released"}
{"seq":3,"item_id":"I3","ref":"MET-1","transition":"claimed","pr":{"repo":"acme/app","number":12}}
{"seq":4,"item_id":"I4","ref":"MISSING","transition":"ready"}
{"seq":5,"item_id":"I5","ref":"MISSING","transition":"pr_open","pr":{"repo":"acme/app","number":13}}
`
			var notes bytes.Buffer
			if err := gh.Publish(t.Context(), options, strings.NewReader(input), io.Discard, &notes); err != nil {
				t.Fatal(err)
			}
			if scans != 1 || writes != 2 || strings.Count(notes.String(), "no unique source issue; skipped") != 3 {
				t.Fatal(scans, writes, notes.String())
			}
			state, err := loadPublishState(options.StateFile)
			if err != nil || state.Seq != 5 || !slices.Equal(state.Completed, []string{"I5//pr_open"}) {
				t.Fatal(state, err)
			}
			if err := gh.Publish(t.Context(), options, strings.NewReader(input), io.Discard, io.Discard); err != nil {
				t.Fatal(err)
			}
			if scans != 1 || writes != 2 {
				t.Fatal("replayed acknowledged records", scans, writes)
			}
			if err := gh.Publish(t.Context(), options, strings.NewReader(`{"seq":6,"item_id":"I3","ref":"MET-1","transition":"claim_released"}`), io.Discard, io.Discard); err != nil {
				t.Fatal(err)
			}
			if scans != 2 || writes != 3 || held {
				t.Fatal("fresh release snapshot", scans, writes, held)
			}
		})
	}
}

func TestCommentPublisherEmptySnapshotAndReadFailures(t *testing.T) {
	for _, tc := range []struct {
		data    string
		failure bool
	}{
		{`[]`, false}, {`null`, true}, {`[`, true}, {`[] [`, true},
		{`[{"number":0,"labels":[{"name":"metronome"}]}]`, true},
	} {
		t.Run(tc.data, func(t *testing.T) {
			options := publisherOptions(t)
			options.Claim, options.Repo = "comment", "acme/app"
			calls := 0
			gh := GH{Run: func(_ context.Context, args ...string) ([]byte, error) { calls++; return []byte(tc.data), nil }}
			input := `{"seq":1,"item_id":"I1","ref":"missing","transition":"claimed"}` + "\n" + `{"seq":2,"item_id":"I2","ref":"also-missing","transition":"done"}`
			err := gh.Publish(t.Context(), options, strings.NewReader(input), io.Discard, io.Discard)
			if (err != nil) != tc.failure || calls != 1 {
				t.Fatal(err, calls)
			}
			state, err := loadPublishState(options.StateFile)
			if err != nil || tc.failure && state.Seq != 0 || !tc.failure && state.Seq != 2 {
				t.Fatal(state, err)
			}
		})
	}
}

func TestCommentPublisherVerifiesPostedAuthor(t *testing.T) {
	for _, response := range []string{`{"user":{"login":"pat"}}`, `{"user":{"login":"PAT"}}`, `{"user":{"login":"example-app[bot]"}}`, `{"user":{}}`, `{}`, `null`, `invalid`} {
		t.Run(response, func(t *testing.T) {
			for _, release := range []bool{false, true} {
				options := publisherOptions(t)
				options.Claim = "comment"
				record := claimedRecord
				history := `[]`
				body := "/metronome claim laptop-a"
				if release {
					record = `{"seq":1,"item_id":"I1","ref":"acme/app#7","transition":"done"}`
					body = "/metronome unclaim laptop-a"
					history = `[{"id":1,"body":"/metronome claim laptop-a","user":{"login":"pat"}}]`
				}
				issueRead := ghExchange{args: []string{"api", "repos/acme/app/issues/7"}, response: `{"number":7,"state":"open"}`}
				claimRead := ghExchange{args: []string{"api", "--paginate", "repos/acme/app/issues/7/comments?per_page=100"}, response: history}
				write := claimCommentCall(body)
				write.response = response
				gh, check := exchanges(t, []ghExchange{issueRead, claimRead, write})
				var out bytes.Buffer
				err := gh.Publish(t.Context(), options, strings.NewReader(record), &out, io.Discard)
				check()
				valid := response == `{"user":{"login":"pat"}}` || response == `{"user":{"login":"PAT"}}`
				state, stateErr := loadPublishState(options.StateFile)
				if stateErr != nil || valid && (err != nil || state.Seq != 1) || !valid && (err == nil || state.Seq != 0 || out.Len() != 0) {
					t.Fatal(err, state, stateErr, out.String())
				}
				if !valid {
					var author *ClaimAuthorError
					if !errors.As(err, &author) || !strings.Contains(err.Error(), "publishing credentials must match --claim-login/--assignee") {
						t.Fatal(err)
					}
					// After fixing credentials/identity and cleaning up the wrong author's command,
					// the pending record can be retried and acknowledged.
					gh, check = exchanges(t, []ghExchange{issueRead, claimRead, claimCommentCall(body)})
					if err := gh.Publish(t.Context(), options, strings.NewReader(record), io.Discard, io.Discard); err != nil {
						t.Fatal(err)
					}
					check()
					state, err = loadPublishState(options.StateFile)
					if err != nil || state.Seq != 1 {
						t.Fatal(state, err)
					}
				}
			}
		})
	}
}

func TestCommentPublisherLegacyReadFailure(t *testing.T) {
	options := publisherOptions(t)
	options.Claim, options.Repo = "comment", "acme/app"
	gh := GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
		return []byte(`[]`), errors.New("later issue page failed")
	}}
	err := gh.Publish(t.Context(), options, strings.NewReader(`{"seq":1,"item_id":"I1","ref":"MET-1","transition":"claimed"}`), io.Discard, io.Discard)
	state, stateErr := loadPublishState(options.StateFile)
	if err == nil || !strings.Contains(err.Error(), "later issue page failed") || stateErr != nil || state.Seq != 0 {
		t.Fatal(err, state, stateErr)
	}
}

func TestCommentPublisherCachesProjectLegacyLookup(t *testing.T) {
	calls := 0
	gh := GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
		calls++
		if args[1] != "graphql" {
			t.Fatal(args)
		}
		return []byte(`{"data":{"repositoryOwner":{"projectV2":{"items":{"pageInfo":{"hasNextPage":false},"nodes":[]}}}}}`), nil
	}}
	options := publisherOptions(t)
	options.Claim = "comment"
	input := `{"seq":1,"item_id":"I1","ref":"missing","transition":"claimed"}` + "\n" + `{"seq":2,"item_id":"I2","ref":"other","transition":"done"}`
	if err := gh.Publish(t.Context(), options, strings.NewReader(input), io.Discard, io.Discard); err != nil || calls != 1 {
		t.Fatal(err, calls)
	}
}

func TestCommentLegacyOpenPreference(t *testing.T) {
	for _, project := range []bool{false, true} {
		for _, states := range [][]string{{"open", "closed"}, {"OPEN", "open"}, {"", "closed"}, {"closed"}} {
			for _, transition := range []string{"claimed", "adopted", "done", "dropped", flow.TransitionClaimReleased} {
				t.Run(fmt.Sprintf("project=%v/%v/%s", project, states, transition), func(t *testing.T) {
					options := publisherOptions(t)
					options.Claim = "comment"
					if !project {
						options.Repo = "acme/app"
					}
					var pages string
					for i, state := range states {
						entry := map[string]any{"number": i + 7, "state": state, "body": "Metronome: MET-1", "labels": []map[string]string{{"name": "metronome"}}}
						var data []byte
						if project {
							entry["__typename"] = "Issue"
							entry["repository"] = map[string]string{"nameWithOwner": "acme/app"}
							data, _ = json.Marshal(map[string]any{"data": map[string]any{"repositoryOwner": map[string]any{"projectV2": map[string]any{"items": map[string]any{"pageInfo": map[string]any{"hasNextPage": i < len(states)-1, "endCursor": "next"}, "nodes": []any{map[string]any{"content": entry}}}}}}})
						} else {
							data, _ = json.Marshal([]any{entry})
						}
						pages += string(data)
					}
					acquire := transition == "claimed" || transition == "adopted"
					want := len(states) == 1 || states[0] == "open" && states[1] == "closed"
					scans, writes := 0, 0
					gh := GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
						if args[1] == "graphql" || strings.Contains(strings.Join(args, " "), "issues?state=all") {
							scans++
							return []byte(pages), nil
						}
						if !strings.Contains(strings.Join(args, " "), "issues/7/comments") {
							t.Fatal(args)
						}
						if len(args) == 4 && args[2] == "-f" {
							writes++
							return []byte(`{"user":{"login":"pat"}}`), nil
						}
						if acquire {
							return []byte(`[]`), nil
						}
						return []byte(`[{"id":1,"body":"/metronome claim laptop-a","user":{"login":"pat"}}]`), nil
					}}
					input := fmt.Sprintf(`{"seq":1,"item_id":"I1","ref":"MET-1","transition":%q}`, transition)
					// Acquisition and release must select the same unique open issue.
					if acquire {
						input += "\n" + `{"seq":2,"item_id":"I1","ref":"MET-1","transition":"claim_released"}`
					}
					var notes bytes.Buffer
					if err := gh.Publish(t.Context(), options, strings.NewReader(input), io.Discard, &notes); err != nil {
						t.Fatal(err)
					}
					expectedWrites := 0
					if want {
						expectedWrites = 1
					}
					if want && acquire {
						expectedWrites = 2
					}
					state, err := loadPublishState(options.StateFile)
					seq := int64(1)
					if acquire {
						seq = 2
					}
					if err != nil || state.Seq != seq || scans != 1 || writes != expectedWrites {
						t.Fatal(state, err, scans, writes, expectedWrites, notes.String())
					}
					if !want && !strings.Contains(notes.String(), "no unique source issue; skipped") {
						t.Fatal(notes.String())
					}
				})
			}
		}
	}
}

func TestCommentLegacyReleaseAcrossRoundsWithClosedDuplicate(t *testing.T) {
	for _, acquire := range []string{"claimed", "adopted"} {
		for _, release := range []string{"done", "dropped", flow.TransitionClaimReleased} {
			t.Run(acquire+"/"+release, func(t *testing.T) {
				options := publisherOptions(t)
				options.Claim, options.Repo = "comment", "acme/app"
				history := []map[string]any{}
				var posted []string
				scans := 0
				gh := GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
					switch {
					case slices.Equal(args, []string{"api", "--paginate", "repos/acme/app/issues?state=all&per_page=100&labels=metronome"}):
						scans++
						return []byte(`[{"number":7,"state":"open","body":"Metronome: MET-1","labels":[{"name":"metronome"}]}]
[{"number":8,"state":"closed","body":"Metronome: MET-1","labels":[{"name":"metronome"}]}]`), nil
					case slices.Equal(args, []string{"api", "--paginate", "repos/acme/app/issues/7/comments?per_page=100"}):
						return json.Marshal(history)
					case len(args) == 4 && args[0] == "api" && args[1] == "repos/acme/app/issues/7/comments" && args[2] == "-f":
						body := strings.TrimPrefix(args[3], "body=")
						posted = append(posted, body)
						history = append(history, map[string]any{"id": len(history) + 1, "body": body, "user": map[string]string{"login": "pat"}})
						return []byte(`{"user":{"login":"pat"}}`), nil
					default:
						t.Fatalf("unexpected gh operation: %q", args)
						return nil, nil
					}
				}}
				// Use distinct invocations and live comments, as the stored publisher does.
				for i, transition := range []string{acquire, release} {
					input := fmt.Sprintf(`{"seq":%d,"item_id":"I1","ref":"MET-1","transition":%q}`, i+1, transition)
					var notes bytes.Buffer
					if err := gh.Publish(t.Context(), options, strings.NewReader(input), io.Discard, &notes); err != nil || notes.Len() != 0 {
						t.Fatal(err, notes.String())
					}
				}
				claims, err := gh.CommentClaims(t.Context(), "acme/app", 7)
				state, stateErr := loadPublishState(options.StateFile)
				if err != nil || stateErr != nil || len(claims) != 0 || state.Seq != 2 || scans != 2 || !slices.Equal(posted, []string{"/metronome claim laptop-a", "/metronome unclaim laptop-a"}) {
					t.Fatal(claims, err, state, stateErr, scans, posted)
				}
			})
		}
	}
}
