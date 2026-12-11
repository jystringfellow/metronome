package flow_test

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/flow"
)

func aliasPartial(aliases map[string][]string) flow.PartialReviewSettings {
	return flow.PartialReviewSettings{AIReviewerAliases: &aliases}
}

func TestAIReviewerAliasSettingsNormalise(t *testing.T) {
	settings, err := aliasPartial(map[string][]string{" Acme-Reviewer[bot] ": {" Reviewer-Bot ", "other-login[bot]", "reviewer-bot"}}).Merge(flow.DefaultReviewSettings())
	if want := map[string][]string{"acme-reviewer": {"other-login", "reviewer-bot"}}; err != nil || !reflect.DeepEqual(settings.AIReviewerAliases, want) {
		t.Fatalf("aliases = %v (%v), want %v", settings.AIReviewerAliases, err, want)
	}
	if data, _ := json.Marshal(settings); !strings.Contains(string(data), `"ai_reviewer_aliases":{"acme-reviewer":["other-login","reviewer-bot"]}`) {
		t.Fatalf("aliases JSON %s", data)
	}
	cleared, err := aliasPartial(map[string][]string{}).Merge(settings)
	if data, _ := json.Marshal(cleared); err != nil || cleared.AIReviewerAliases != nil || strings.Contains(string(data), "ai_reviewer_aliases") {
		t.Fatalf("cleared = %s (%v)", data, err)
	}
	if !flow.AIReviewerAliasesEqual(nil, map[string][]string{}) {
		t.Fatal("nil and empty aliases must be equal")
	}
}

func TestAIReviewerAliasSettingsValidation(t *testing.T) {
	for _, test := range []struct {
		name    string
		aliases map[string][]string
		want    string
	}{
		{"empty alias login", map[string][]string{"acme-reviewer": {" "}}, `invalid GitHub login ""`},
		{"empty reviewer login", map[string][]string{"": {"reviewer-bot"}}, `invalid GitHub login ""`},
		{"invalid alias login", map[string][]string{"acme-reviewer": {"bad login"}}, "invalid GitHub login"},
		{"no aliases", map[string][]string{"acme-reviewer": {}}, "has no alias logins"},
		{"alias equals key", map[string][]string{"acme-reviewer": {"Acme-Reviewer[bot]"}}, "equals its AI reviewer login"},
		{"reviewer listed twice", map[string][]string{"acme-reviewer": {"reviewer-bot"}, "ACME-reviewer": {"other-login"}}, "listed twice"},
		{"alias under two keys", map[string][]string{"acme-reviewer": {"reviewer-bot"}, "second-reviewer": {"reviewer-bot"}}, "is listed under AI reviewers"},
		{"alias is another key", map[string][]string{"acme-reviewer": {"second-reviewer"}, "second-reviewer": {"reviewer-bot"}}, "is itself an AI reviewer"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := aliasPartial(test.aliases).Merge(flow.DefaultReviewSettings())
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestAIReviewerAliasCanApprove(t *testing.T) {
	settings := flow.DefaultReviewSettings()
	settings.RequiredAIReviewers = []string{"acme-reviewer"}
	if _, required := settings.RequiredAIReviewerFor("reviewer-bot"); required || !settings.CanApprove("reviewer-bot") {
		t.Fatal("without aliases reviewer-bot is an ordinary approver")
	}
	settings.AIReviewerAliases = map[string][]string{"acme-reviewer": {"reviewer-bot"}}
	for _, login := range []string{"reviewer-bot", "Reviewer-Bot[bot]", "acme-reviewer"} {
		if reviewer, required := settings.RequiredAIReviewerFor(login); settings.CanApprove(login) || !required || reviewer != "acme-reviewer" {
			t.Fatalf("%q: CanApprove %v, reviewer %q %v", login, settings.CanApprove(login), reviewer, required)
		}
	}
	if !settings.CanApprove("acme-human") || !slices.Equal(settings.RequiredAIReviewerLogins("acme-reviewer"), []string{"acme-reviewer", "reviewer-bot"}) {
		t.Fatal(settings.RequiredAIReviewerLogins("acme-reviewer"))
	}
	if settings.RequiredAIReviewers = []string{"second-reviewer"}; !settings.CanApprove("reviewer-bot") {
		t.Fatal("an alias of an unlisted reviewer has no effect")
	}
	settings.RequiredAIReviewers = []string{"acme-reviewer", "reviewer-bot"}
	if reviewer, _ := settings.RequiredAIReviewerFor("reviewer-bot"); reviewer != "reviewer-bot" || len(settings.RequiredAIReviewerLogins("acme-reviewer")) != 1 {
		t.Fatalf("a listed alias counts only as itself, got %q", reviewer)
	}
}

func TestAIReviewerAliasInheritance(t *testing.T) {
	defaults := map[string][]string{"acme-reviewer": {"reviewer-bot"}}
	h := newHarness(t, func(cfg *flow.Config) { cfg.WorkstreamDefaults.Review.AIReviewerAliases = &defaults })
	check := func(want map[string][]string, source string) {
		t.Helper()
		view := workstreamView(h.reload(), "default")
		if !reflect.DeepEqual(view.Review.AIReviewerAliases, want) || view.Sources["review.ai_reviewer_aliases"] != source {
			t.Fatalf("aliases %v from %q, want %v from %q", view.Review.AIReviewerAliases, view.Sources["review.ai_reviewer_aliases"], want, source)
		}
	}
	check(defaults, flow.SettingSourceDefaults)
	own := map[string][]string{"acme-reviewer": {"other-login"}}
	result := h.ok(h.eng.SetReviewSettings(ctx(), "operator", "own-aliases", "default", aliasPartial(own)))
	wantEventTypes(t, result, flow.EvWorkstreamReviewSet)
	check(own, flow.SettingSourceWorkstream)
	h.ok(h.eng.InheritWorkstreamSettings(ctx(), "operator", "inherit-aliases", "default", []string{"review.ai_reviewer_aliases"}))
	check(defaults, flow.SettingSourceDefaults)
}

func TestAIReviewerAliasChangeClosesReviewAsk(t *testing.T) {
	h, req := reviewAskHarness(t)
	h.raiseReview(req)
	askID := h.inbox("pat")[0].ID
	result := h.ok(h.eng.SetReviewSettings(ctx(), "operator", "set-aliases", "default", aliasPartial(map[string][]string{"ai": {"reviewer-bot"}})))
	wantEventTypes(t, result, flow.EvWorkstreamReviewSet, flow.EvFlagResolved)
	var closed struct {
		ID     string `json:"flag_id"`
		Answer string `json:"answer"`
	}
	if err := json.Unmarshal(result.Events[1].Data, &closed); err != nil || closed.ID != askID || closed.Answer != "review settings changed" {
		t.Fatalf("unexpected review ask resolution: %+v (%v)", closed, err)
	}
	if inbox := h.inbox("pat"); len(inbox) != 0 {
		t.Fatalf("expected review ask to close, got %v", inbox)
	}
}
