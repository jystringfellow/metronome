package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
					return []byte(`{}`), nil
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
		want            bool
	}{
		{`[{"number":1,"body":"Metronome: MET-1"}]`, "MET-1", "acme/app", true},
		{`[{"number":1,"body":"Metronome: MET-1"}][{"number":2,"body":"Metronome: MET-1"}]`, "MET-1", "acme/app", false},
		{`[{"number":1,"body":"Metronome: MET-2"}]`, "MET-1", "acme/app", false},
		{`[{"number":1,"body":"Metronome: MET-1","pull_request":{}}]`, "MET-1", "acme/app", false},
		{`null`, "MET-1", "acme/app", false},
		{`[]`, "MET-1", "", false},
		{`[]`, "other/app#1", "acme/app", false},
	} {
		t.Run(tc.data+tc.ref+tc.repo, func(t *testing.T) {
			gh := GH{Run: func(_ context.Context, args ...string) ([]byte, error) {
				if !slices.Equal(args, []string{"api", "--paginate", "repos/acme/app/issues?state=all&per_page=100"}) {
					t.Fatal(args)
				}
				return []byte(tc.data), nil
			}}
			issue, err := gh.resolveCommentIssue(t.Context(), PublishOptions{Repo: tc.repo}, tc.ref)
			if (err == nil) != tc.want || tc.want && (issue == nil || issue.Number != 1) {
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
			return nil, nil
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
		apiCall("repos/acme/app/issues/7/comments", "-f", "body=/metronome claim laptop-a"),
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
