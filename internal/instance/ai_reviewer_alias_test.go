package instance

import (
	"reflect"
	"strings"
	"testing"
)

func TestAIReviewerAliasInstanceConfig(t *testing.T) {
	cfg, err := Parse(strings.NewReader(`{"version":1,"workstream_defaults":{"review":{"ai_reviewer_aliases":{"acme-reviewer":["reviewer-bot"]}}},"workstreams":[{"name":"example","review":{"required_ai_reviewers":["acme-reviewer"],"ai_reviewer_aliases":{"Acme-Reviewer[bot]":["Reviewer-Bot","other-login"]}}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	review := cfg.Workstreams[0].Review
	if review == nil || review.AIReviewerAliases == nil || !reflect.DeepEqual(*review.AIReviewerAliases, map[string][]string{"Acme-Reviewer[bot]": {"Reviewer-Bot", "other-login"}}) {
		t.Fatal(review)
	}
	for _, invalid := range []string{
		`{"ai_reviewer_aliases":{"acme-reviewer":["acme-reviewer"]}}`,
		`{"ai_reviewer_aliases":{"acme-reviewer":[""]}}`,
		`{"ai_reviewer_aliases":{"acme-reviewer":["reviewer-bot"],"second-reviewer":["reviewer-bot"]}}`,
		`{"ai_reviewer_aliases":{"acme-reviewer":["second-reviewer"],"second-reviewer":["reviewer-bot"]}}`,
	} {
		if _, err := Parse(strings.NewReader(`{"version":1,"workstreams":[{"name":"example","review":` + invalid + `}]}`)); err == nil {
			t.Fatalf("accepted %s", invalid)
		}
		if _, err := Parse(strings.NewReader(`{"version":1,"workstream_defaults":{"review":` + invalid + `}}`)); err == nil {
			t.Fatalf("accepted defaults %s", invalid)
		}
	}
}
