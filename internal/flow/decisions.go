package flow

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type PlanDecision struct {
	Question string   `json:"question"`
	Options  []string `json:"options,omitempty"`
	Assumed  string   `json:"assumed"`
	Affects  []int    `json:"affects,omitempty"`
}

type DecisionOverride struct {
	Decision int    `json:"decision"`
	Answer   string `json:"answer"`
}

type DecisionAnswer struct {
	Question   string    `json:"question"`
	Assumed    string    `json:"assumed"`
	Answer     string    `json:"answer"`
	AnsweredBy string    `json:"answered_by"`
	AnsweredAt time.Time `json:"answered_at"`
	Affects    []int     `json:"affects,omitempty"`
}

func validDecisionText(text string) bool {
	if !utf8.ValidString(text) || strings.TrimSpace(text) == "" || utf8.RuneCountInString(text) > 2000 {
		return false
	}
	return strings.IndexFunc(text, func(char rune) bool {
		return unicode.IsControl(char) && char != '\n' && char != '\t'
	}) < 0
}

func validateDecisions(decisions []PlanDecision, sliceCount int) error {
	if len(decisions) > 10 {
		return fail(CodeInvalid, "a plan can have at most 10 decisions")
	}
	for index, decision := range decisions {
		if !validDecisionText(decision.Question) || !validDecisionText(decision.Assumed) {
			return fail(CodeInvalid, "decision %d needs a question and an assumed answer of 1 to 2000 runes with no control characters other than newline and tab", index+1)
		}
		if len(decision.Options) > 10 {
			return fail(CodeInvalid, "decision %d can have at most 10 options", index+1)
		}
		for _, option := range decision.Options {
			if !validDecisionText(option) {
				return fail(CodeInvalid, "decision %d has an invalid option: use 1 to 2000 runes with no control characters other than newline and tab", index+1)
			}
		}
		seen := map[int]bool{}
		for _, position := range decision.Affects {
			if position < 1 || position > sliceCount {
				return fail(CodeInvalid, "decision %d lists affects %d, but the plan has %d slices", index+1, position, sliceCount)
			}
			if seen[position] {
				return fail(CodeInvalid, "decision %d repeats affects position %d", index+1, position)
			}
			seen[position] = true
		}
	}
	return nil
}

func sortDecisionOverrides(overrides []DecisionOverride) []DecisionOverride {
	sorted := slices.Clone(overrides)
	slices.SortFunc(sorted, func(left, right DecisionOverride) int { return cmp.Compare(left.Decision, right.Decision) })
	return sorted
}

func ValidateDecisionOverrides(decisions []PlanDecision, overrides []DecisionOverride) error {
	seen := map[int]bool{}
	for _, override := range overrides {
		position := override.Decision
		if position < 1 || position > len(decisions) {
			return fail(CodeInvalid, "unknown decision %d", position)
		}
		if seen[position] {
			return fail(CodeInvalid, "decision %d has more than one override", position)
		}
		seen[position] = true
		if !validDecisionText(override.Answer) {
			return fail(CodeInvalid, "decision %d needs an answer of 1 to 2000 runes with no control characters other than newline and tab", position)
		}
		decision := decisions[position-1]
		if override.Answer != decision.Assumed && len(decision.Affects) != 0 {
			return fail(CodeConflict, "decision %d affects slices %v; changing it needs a new plan: send it back with the reason", position, decision.Affects)
		}
	}
	return nil
}

func answerDecisions(decisions []PlanDecision, overrides []DecisionOverride, actor string, at time.Time) []DecisionAnswer {
	answersByPosition := make(map[int]string, len(overrides))
	for _, override := range overrides {
		answersByPosition[override.Decision] = override.Answer
	}
	var answers []DecisionAnswer
	for index, decision := range decisions {
		answer, ok := answersByPosition[index+1]
		if !ok {
			answer = decision.Assumed
		}
		answers = append(answers, DecisionAnswer{Question: decision.Question, Assumed: decision.Assumed, Answer: answer,
			AnsweredBy: actor, AnsweredAt: at, Affects: slices.Clone(decision.Affects)})
	}
	return answers
}

func planDecisionText(decisions []PlanDecision, recorded bool) string {
	if len(decisions) == 0 {
		return ""
	}
	var text strings.Builder
	heading, label := "Decisions (assumed answers)", "Assumed"
	if recorded {
		heading, label = "Decisions (assumed answers recorded)", "Answer"
	}
	fmt.Fprintf(&text, "\n%s:", heading)
	for index, decision := range decisions {
		fmt.Fprintf(&text, "\n%d. %s\n   %s: %s", index+1, decision.Question, label, decision.Assumed)
	}
	return text.String()
}
