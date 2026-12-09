package flow

import (
	"slices"
	"time"
)

const SystemActor = "metronome"

type Limits struct {
	Ready            int `json:"ready"`
	ReadyRefillBelow int `json:"ready_refill_below"`
	Plan             int `json:"plan"`
	Execute          int `json:"execute"`
	Review           int `json:"review"`
	PerApprover      int `json:"per_approver"`
	Release          int `json:"release"`
}

// readyRefillBelow returns the configured threshold up to a Ready limit of 10,
// then six tenths of the limit rounded down, with a minimum of one.
func (l Limits) readyRefillBelow(readyLimit int) int {
	if readyLimit <= 10 {
		return l.ReadyRefillBelow
	}
	return max(1, (readyLimit/10)*6+(readyLimit%10)*6/10)
}

type Config struct {
	Skills              SkillPolicy      `json:"-"`
	SkillRetention      time.Duration    `json:"-"`
	ApprovalVerifier    ApprovalVerifier `json:"-"`
	WorkstreamCreation  string           `json:"-"`
	DeclaredWorkstreams map[string]bool  `json:"-"`
	// CriteriaSyncActor is the resolved configured GitHub poller identity only.
	CriteriaSyncActor  string              `json:"-"`
	Forks              map[string]string   `json:"-"`
	WorkstreamDefaults WorkstreamDefaults  `json:"-"`
	Operators          []string            `json:"-"`
	IntakeActors       []string            `json:"-"`
	Members            map[string][]string `json:"-"`
	ServiceActors      map[string]bool     `json:"-"`
	SafeIdentity       func(string) bool   `json:"-"`
	SignIn             bool                `json:"-"`
	Loops              LoopPolicy          `json:"-"`
	Limits             Limits              `json:"limits"`
	Lease              time.Duration       `json:"lease"`
	StallTimeout       time.Duration       `json:"stall_timeout"`
	AskTimeout         time.Duration       `json:"ask_timeout"`
	GitHubWebURL       string              `json:"-"`
}

func (c Config) isOperator(who string) bool {
	return slices.Contains(c.Operators, who)
}

func (c Config) mayApplySourceOwner(who string) bool {
	return c.isOperator(who) || slices.Contains(c.IntakeActors, who)
}

type StageLimits struct {
	Ready   int `json:"ready"`
	Plan    int `json:"plan"`
	Execute int `json:"execute"`
	Review  int `json:"review"`
	Release int `json:"release"`
}

func (l Limits) Stages() StageLimits {
	return StageLimits{Ready: l.Ready, Plan: l.Plan, Execute: l.Execute, Review: l.Review, Release: l.Release}
}

type PartialLimits struct {
	Ready   *int `json:"ready,omitempty"`
	Plan    *int `json:"plan,omitempty"`
	Execute *int `json:"execute,omitempty"`
	Review  *int `json:"review,omitempty"`
	Release *int `json:"release,omitempty"`
}

func (p PartialLimits) merge(l StageLimits) (StageLimits, error) {
	for target, value := range map[*int]*int{&l.Ready: p.Ready, &l.Plan: p.Plan, &l.Execute: p.Execute, &l.Review: p.Review, &l.Release: p.Release} {
		if value != nil {
			if *value < 0 {
				return l, fail(CodeInvalid, "limits must be nonnegative")
			}
			*target = *value
		}
	}
	return l, nil
}

func DefaultConfig() Config {
	return Config{
		Limits: Limits{
			Ready:            10,
			ReadyRefillBelow: 6,
			Plan:             3,
			Execute:          5,
			Review:           8,
			PerApprover:      2,
			Release:          2,
		},
		Lease:        15 * time.Minute,
		StallTimeout: 2 * time.Hour,
		AskTimeout:   24 * time.Hour,
	}
}
