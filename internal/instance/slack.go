package instance

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jystringfellow/metronome/internal/validation"
)

type Slack struct {
	EmailDomains []string `json:"email_domains"`
	Every        string   `json:"every,omitempty"`
}

func (s Slack) Interval() time.Duration {
	interval, _ := s.interval()
	return interval
}

func (s Slack) interval() (time.Duration, error) {
	if s.Every == "" {
		return time.Minute, nil
	}
	return time.ParseDuration(s.Every)
}

var domainLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func (cfg Config) checkSlack(issues *validation.Issues) {
	if cfg.BoardURL != "" {
		board, err := parseHTTP(cfg.BoardURL, false)
		if err != nil || board.RawQuery != "" {
			if issues.Add("board_url", fmt.Errorf("board_url must be a safe HTTPS URL without a query or fragment (HTTP allowed on loopback)")) {
				return
			}
		}
	}
	slack := cfg.Slack
	if slack == nil {
		return
	}
	if cfg.Auth == nil || cfg.Auth.ActorClaim != "email" || !cfg.Auth.RequireEmailVerified {
		if issues.Add("slack", fmt.Errorf("slack requires auth with actor_claim=email and require_email_verified=true")) {
			return
		}
	}
	if cfg.BoardURL == "" {
		if issues.Add("board_url", fmt.Errorf("slack requires board_url")) {
			return
		}
	}
	if len(slack.EmailDomains) == 0 {
		if issues.Add("slack.email_domains", fmt.Errorf("slack email_domains must not be empty")) {
			return
		}
	}
	seen := make(map[string]bool)
	for index, domain := range slack.EmailDomains {
		if len(domain) > 253 || seen[domain] {
			if issues.Add(validation.Path("slack.email_domains", index), fmt.Errorf("slack email_domains must contain unique lowercase bare domains")) {
				return
			}
		}
		for _, label := range strings.Split(domain, ".") {
			if !domainLabel.MatchString(label) {
				if issues.Add(validation.Path("slack.email_domains", index), fmt.Errorf("slack email_domains must contain unique lowercase bare domains")) {
					return
				}
			}
		}
		seen[domain] = true
	}
	if cfg.Auth != nil && cfg.Auth.ActorDomain != "" && (len(slack.EmailDomains) != 1 || !strings.EqualFold(slack.EmailDomains[0], cfg.Auth.ActorDomain)) {
		if issues.Add("slack.email_domains", fmt.Errorf("slack email_domains must match auth actor_domain")) {
			return
		}
	}
	interval, err := slack.interval()
	if err != nil {
		if issues.Add("slack.every", fmt.Errorf("slack every: %w", err)) {
			return
		}
	} else if interval <= 0 {
		if issues.Add("slack.every", fmt.Errorf("slack every must be a positive duration")) {
			return
		}
	}
}
