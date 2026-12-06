package github

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestTeamNoticePRReachTimes(t *testing.T) {
	const old = `{"__typename":"CheckRun","name":"build","status":"COMPLETED","conclusion":"FAILURE","startedAt":"2026-12-03T08:00:00Z"}`
	const build = `{"__typename":"CheckRun","name":"build","status":"COMPLETED","conclusion":"SUCCESS","startedAt":"2026-12-03T08:02:00Z","completedAt":"2026-12-03T08:04:00Z"}`
	const status = `{"__typename":"StatusContext","context":"verify","state":"SUCCESS","startedAt":"2026-12-03T08:05:00Z"}`
	for _, test := range []struct {
		name, rollup, completion string
		checks                   Checks
	}{
		{"latest completion", status + "," + build + "," + old, "2026-12-03T08:05:00Z", ChecksSuccess},
		{"check run completion", build + "," + old, "2026-12-03T08:04:00Z", ChecksSuccess},
		{"missing time", build + `,` + strings.ReplaceAll(status, `,"startedAt":"2026-12-03T08:05:00Z"`, ""), "", ChecksSuccess},
		{"red", build + `,` + strings.ReplaceAll(status, "SUCCESS", "FAILURE"), "", ChecksFailure},
		{"pending", build + `,` + strings.ReplaceAll(status, "SUCCESS", "PENDING"), "", ChecksPending},
		{"empty", "", "", ChecksNone},
	} {
		t.Run(test.name, func(t *testing.T) {
			pr, err := ParsePR("acme/app", []byte(`{"number":1,"state":"CLOSED","closedAt":"2026-12-03T08:06:00Z","statusCheckRollup":[`+test.rollup+`]}`))
			if err != nil {
				t.Fatal(err)
			}
			want, _ := time.Parse(time.RFC3339, test.completion)
			if pr.HeadChecks != test.checks || !pr.ChecksGreenAt.Equal(want) || pr.ClosedAt.Format(time.RFC3339) != "2026-12-03T08:06:00Z" {
				t.Fatalf("unexpected reach times or result: %+v", pr.Snapshot)
			}
		})
	}
}

func TestPRURLRef(t *testing.T) {
	for _, suffix := range []string{"", "/", "/files", "/commits", "/checks"} {
		if ref, ok := PRURLRef("https://github.com/ACME/App/pull/12" + suffix); !ok || ref != "acme/app#12" {
			t.Fatal(suffix, ref, ok)
		}
	}
	for _, value := range []string{"acme/app#12", "https://github.com/acme/app/issues/12", "https://example.com/acme/app/pull/12", "https://github.com/acme/app/pull/0", "https://github.com/acme/../pull/12"} {
		if ref, ok := PRURLRef(value); ok || ref != "" {
			t.Fatal(value, ref, ok)
		}
	}
}

func TestParsePRRefAndSourceChoice(t *testing.T) {
	for _, ref := range []string{"ACME/App#12", "https://github.com/ACME/App/pull/12", "https://github.com/ACME/App/pull/12/files"} {
		repo, number, err := ParsePRRef(ref)
		if err != nil || repo != "acme/app" || number != 12 {
			t.Fatal(ref, repo, number, err)
		}
	}
	for _, ref := range []string{"acme/..#12", "acme/app#0", "https://example.com/acme/app/pull/12"} {
		if _, _, err := ParsePRRef(ref); err == nil {
			t.Fatal(ref)
		}
	}
	draft := &PullRequest{Snapshot: Snapshot{State: PROpen, Draft: true}}
	ready := &PullRequest{Snapshot: Snapshot{State: PROpen}}
	if pr, err := ChooseSourcePR([]*PullRequest{draft, ready}); err != nil || pr != ready {
		t.Fatal(pr, err)
	}
	if pr, err := ChooseSourcePR([]*PullRequest{draft}); err != nil || pr != draft {
		t.Fatal(pr, err)
	}
	if _, err := ChooseSourcePR([]*PullRequest{ready, ready}); err == nil {
		t.Fatal("expected ambiguity")
	}
}

func TestParseAdoptablePR(t *testing.T) {
	const link = "https://git.example.com/acme/app/pull/12"
	pr, err := ParsePR("acme/app", []byte(`{"number":12,"url":"`+link+`","state":"OPEN","headRefOid":"abc","headRefName":"feature-x","headRepository":{"name":"app"},"headRepositoryOwner":{"login":"acme"},"author":{"login":"pat"},"title":"Export","body":"Export data.\n## Acceptance criteria\n- CSV","labels":[{"name":"tier:2"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if pr.URL != link || pr.WebURL != link {
		t.Fatalf("PR URL = %q, snapshot URL = %q", pr.URL, pr.WebURL)
	}
	req, err := AdoptionFor(pr)
	if err != nil || req.Branch != "feature-x" || req.Author != "pat" || req.Tier == nil || *req.Tier != 2 || req.Intent != "Export data." || !reflect.DeepEqual(req.Criteria, []string{"CSV"}) {
		t.Fatal(req, err)
	}
	pr.CrossRepository = true
	if _, err := AdoptionFor(pr); err == nil || !strings.Contains(err.Error(), "fork") {
		t.Fatal(err)
	}
}

func TestParseAdoptablePRAuthor(t *testing.T) {
	for _, test := range []struct {
		field, author string
		bot           bool
	}{
		{`,"author":{"login":"pat","is_bot":false}`, "pat", false},
		{`,"author":{"login":"app/example-bot","is_bot":true}`, "app/example-bot", true},
		{`,"author":{"login":"example-bot[bot]"}`, "example-bot[bot]", true},
		{`,"author":{"login":"app/","is_bot":true}`, "app/", false},
		{`,"author":null`, "", false},
		{"", "", false},
	} {
		pr, err := ParsePR("acme/app", []byte(`{"number":12,"state":"OPEN","title":"Example","headRepository":{"name":"app"},"headRepositoryOwner":{"login":"acme"}`+test.field+`}`))
		if err != nil || pr.Title != "Example" || pr.Author != test.author || pr.AuthorIsBot != test.bot {
			t.Fatalf("%s: PR=%+v err=%v", test.field, pr, err)
		}
		req, err := AdoptionFor(pr)
		if (err != nil) != (test.author == "") || req.Author != test.author {
			t.Fatalf("adoption changed: %+v %v", req, err)
		}
	}
}

func TestIssueBacklogPRReferences(t *testing.T) {
	issues := []Issue{{Number: 1, Title: "Export", Body: "PR: https://github.com/ACME/app/pull/12\nExport records.\n## Acceptance criteria\n- CSV\nPR: acme/app#13"}}
	items, err := IssueBacklog("acme/app", "pat", issues, nil, "", map[int][]string{1: {"acme/app#12", "acme/app#14"}})
	if err != nil || len(items) != 1 || !reflect.DeepEqual(items[0].PRs, []string{"acme/app#12", "acme/app#13", "acme/app#14"}) || items[0].Intent != "Export records." || !reflect.DeepEqual(items[0].Slices[0].Criteria, []string{"CSV"}) {
		t.Fatal(items, err)
	}
	issues[0].Body = "PR: bad"
	if _, err := IssueBacklog("acme/app", "pat", issues, nil, "", nil); err == nil {
		t.Fatal("expected bad PR error")
	}
}

func TestLinkedPRsRejectIncompleteResponses(t *testing.T) {
	for _, data := range []string{`{"errors":[{"message":"denied"}]}`, `{"data":{"repository":{"issues":{"nodes":[]}}}}`, `{"data":{"repository":{"issues":{"pageInfo":{"hasNextPage":false},"nodes":[{"number":1,"closedByPullRequestsReferences":{"totalCount":11,"nodes":[]}}]}}}}`} {
		if _, err := ParseLinkedPRs([]byte(data)); err == nil {
			t.Fatal(data)
		}
	}
}

func TestGHPRAndLabelledPRArguments(t *testing.T) {
	view := []string{"pr", "view", "12", "--repo", "acme/app", "--json", prFields + ",baseRefOid,baseRefName,title,body,author,headRefName,headRepository,headRepositoryOwner,isCrossRepository,labels"}
	list := []string{"pr", "list", "--repo", "acme/app", "--label", "adopt", "--state", "open", "--limit", "1000", "--json", "number,isCrossRepository,labels"}
	gh, check := exchanges(t, []ghExchange{
		{args: view, response: `{"number":12,"state":"OPEN","headRefOid":"abc","reviewDecision":"REVIEW_REQUIRED","headRefName":"feature-x","headRepository":{"name":"app"},"headRepositoryOwner":{"login":"acme"},"author":{"login":"pat"},"title":"Export"}`},
		{args: view, err: errors.New("GraphQL: Could not resolve to a PullRequest with the number of 12.")},
		{args: list, response: `[{"number":12,"isCrossRepository":true,"labels":[{"name":"adopt"}]}]`},
		{args: list, response: "[" + strings.Repeat(`{"number":12},`, 999) + `{"number":12}]`},
	})
	pr, err := gh.PR(t.Context(), "acme/app", 12)
	if err != nil || pr.Number != 12 || pr.HeadRepo != "acme/app" || pr.ReviewDecision != "REVIEW_REQUIRED" {
		t.Fatal(pr, err)
	}
	if pr, err = gh.PR(t.Context(), "acme/app", 12); pr != nil || err != nil {
		t.Fatal(pr, err)
	}
	labelled, err := gh.LabelledPRs(t.Context(), "acme/app", "adopt")
	if err != nil || !reflect.DeepEqual(labelled, []LabelledPR{{Number: 12, CrossRepository: true, Labels: []string{"adopt"}}}) {
		t.Fatal(labelled, err)
	}
	if _, err = gh.LabelledPRs(t.Context(), "acme/app", "adopt"); err == nil || !strings.Contains(err.Error(), "truncated") {
		t.Fatal(err)
	}
	check()
}

func TestPRReviewCoverage(t *testing.T) {
	view := []string{"pr", "view", "12", "--repo", "acme/app", "--json", prFields + ",baseRefOid,baseRefName,title,body,author,headRefName,headRepository,headRepositoryOwner,isCrossRepository,labels"}
	for _, count := range []int{99, 100, 101} {
		data := `{"number":12,"reviews":[` + strings.Repeat(`{},`, count-1) + `{}]}`
		parsed, err := ParsePR("acme/app", []byte(data))
		if err != nil {
			t.Fatal(err)
		}
		gh, check := exchanges(t, []ghExchange{{args: view, response: data}})
		fetched, err := gh.PR(t.Context(), "acme/app", 12)
		if err != nil {
			t.Fatal(err)
		}
		for _, pr := range []*PullRequest{parsed, fetched} {
			if pr.ReviewsIncomplete != (count >= 100) || len(pr.Reviews) != count {
				t.Fatalf("%d reviews: incomplete=%v, count=%d", count, pr.ReviewsIncomplete, len(pr.Reviews))
			}
			if count >= 100 && (pr.ReviewsGap.Part != "snapshot.reviews" || pr.ReviewsGap.Read != count || pr.ReviewsGap.Total != -1) {
				t.Fatal(pr.ReviewsGap)
			}
		}
		check()
	}
}

func TestAdoptionForRefusals(t *testing.T) {
	pr, err := ParsePR("acme/app", []byte(`{"number":12,"state":"OPEN","headRefOid":"abc","headRefName":"feature-x","headRepository":null,"headRepositoryOwner":{"login":"acme"},"author":{"login":"pat"},"title":"Export"}`))
	if err != nil || pr.HeadRepo != "" {
		t.Fatal(pr, err)
	}
	if _, err := AdoptionFor(pr); err == nil || !strings.Contains(err.Error(), "fork") {
		t.Fatal(err)
	}
	pr.HeadRepo = "acme/app"
	for _, state := range []PRState{PRClosed, PRMerged} {
		pr.State = state
		if _, err := AdoptionFor(pr); err == nil || !strings.Contains(err.Error(), "only open PRs") {
			t.Fatal(err)
		}
	}
	if _, err := ChooseSourcePR([]*PullRequest{pr, nil}); err == nil || !strings.Contains(err.Error(), "none of its PRs is open") {
		t.Fatal(err)
	}
	pr.State = PROpen
	pr.Author = ""
	pr.Draft = true
	if _, err := AdoptionFor(pr); err == nil || !strings.Contains(err.Error(), "no author") {
		t.Fatal(err)
	}
	other := *pr
	other.Number++
	if _, err := ChooseSourcePR([]*PullRequest{pr, &other}); err == nil || !strings.Contains(err.Error(), "a person must decide") {
		t.Fatal(err)
	}
}

func TestGHLinkedPRsPages(t *testing.T) {
	first := `{"data":{"repository":{"issues":{"pageInfo":{"hasNextPage":true,"endCursor":"cursor"},"nodes":[{"number":7,"closedByPullRequestsReferences":{"totalCount":1,"nodes":[{"number":12,"repository":{"nameWithOwner":"ACME/App"}}]}}]}}}}`
	second := `{"data":{"repository":{"issues":{"pageInfo":{"hasNextPage":false},"nodes":[{"number":8,"closedByPullRequestsReferences":{"totalCount":1,"nodes":[{"number":13,"repository":{"nameWithOwner":"acme/app"}}]}}]}}}}`
	gh, check := exchanges(t, []ghExchange{{args: []string{"api", "graphql", "--paginate", "-f", "query=" + linkedPRsQuery, "-f", "owner=acme", "-f", "repo=app", "-f", "label=metronome"}, response: first + "\n" + second}})
	refs, err := gh.LinkedPRs(t.Context(), "acme/app", "metronome")
	if err != nil || !reflect.DeepEqual(refs, map[int][]string{7: {"acme/app#12"}, 8: {"acme/app#13"}}) {
		t.Fatal(refs, err)
	}
	check()
	if _, err := ParseLinkedPRs([]byte(first)); err == nil {
		t.Fatal("accepted missing second page")
	}
}

func TestAdoptionForMissingAndInvalidHeadMetadata(t *testing.T) {
	for _, metadata := range []string{
		`"headRepository":null,"headRepositoryOwner":{"login":"example"}`,
		`"headRepository":{"name":"app"},"headRepositoryOwner":null`,
		`"headRepository":{},"headRepositoryOwner":{"login":"example"}`,
		`"headRepository":{"name":"app"},"headRepositoryOwner":{}`,
		`"headRepository":{"name":".."},"headRepositoryOwner":{"login":"example"}`,
		`"headRepository":{"name":"app/extra"},"headRepositoryOwner":{"login":"example"}`,
	} {
		t.Run(metadata, func(t *testing.T) {
			pr, err := ParsePR("acme/app", []byte(`{"number":12,"state":"OPEN","headRefOid":"abc","headRefName":"topic","author":{"login":"pat"},"title":"Example","isCrossRepository":true,`+metadata+`}`))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := AdoptionFor(pr); err == nil || !strings.Contains(err.Error(), "missing or invalid head repository") {
				t.Fatal(pr, err)
			}
		})
	}
}
