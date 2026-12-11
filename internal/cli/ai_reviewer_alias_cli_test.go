package cli_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func TestWorkstreamAIReviewerAliasesFlag(t *testing.T) {
	e := newEnv(t)
	check := func(want map[string][]string, source string) {
		t.Helper()
		out := e.ok("pat", "workstream", "list", "--json")
		var views []flow.WorkstreamView
		if err := json.Unmarshal([]byte(out), &views); err != nil || len(views) != 1 {
			t.Fatal(out, err)
		}
		if !reflect.DeepEqual(views[0].Review.AIReviewerAliases, want) || views[0].Sources["review.ai_reviewer_aliases"] != source {
			t.Fatalf("want %v from %q: %s", want, source, out)
		}
	}
	check(nil, flow.SettingSourceBuiltIn)
	e.ok("operator", "workstream", "set", "default", "--ai-reviewer-aliases", "Acme-Reviewer[bot]=reviewer-bot, other-login;second=login")
	check(map[string][]string{"acme-reviewer": {"other-login", "reviewer-bot"}, "second": {"login"}}, flow.SettingSourceWorkstream)
	for _, value := range []string{"acme-reviewer", "acme-reviewer=acme-reviewer", "acme-reviewer=", "acme-reviewer=a;acme-reviewer=b", "acme-reviewer=reviewer-bot;second=reviewer-bot", "acme-reviewer=second;second=login"} {
		if out, code := e.run("operator", "workstream", "set", "default", "--ai-reviewer-aliases", value); code == 0 {
			t.Fatal(value, out)
		}
	}
	e.ok("operator", "workstream", "set", "default", "--ai-reviewer-aliases", "")
	check(nil, flow.SettingSourceWorkstream)
	e.ok("operator", "workstream", "set", "default", "--ai-reviewer-aliases", "acme-reviewer=reviewer-bot")
	e.ok("operator", "workstream", "set", "default", "--inherit", "review.ai_reviewer_aliases")
	check(nil, flow.SettingSourceBuiltIn)
	if out := e.ok("pat", "help"); !strings.Contains(out, "--ai-reviewer-aliases") {
		t.Fatal(out)
	}
}
