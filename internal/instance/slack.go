package instance

import (
	"fmt"
	"regexp"
	"strings"
	"time"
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

func (cfg Config) validateSlack() error {
	if cfg.BoardURL != "" {
		board, err := parseHTTP(cfg.BoardURL, false)
		if err != nil || board.RawQuery != "" {
			return fmt.Errorf("board_url must be a safe HTTPS URL without a query or fragment (HTTP allowed on loopback)")
		}
	}
	slack := cfg.Slack
	if slack == nil {
		return nil
	}
	if cfg.Auth == nil || cfg.Auth.ActorClaim != "email" || !cfg.Auth.RequireEmailVerified {
		return fmt.Errorf("slack requires auth with actor_claim=email and require_email_verified=true")
	}
	if cfg.BoardURL == "" {
		return fmt.Errorf("slack requires board_url")
	}
	if len(slack.EmailDomains) == 0 {
		return fmt.Errorf("slack email_domains must not be empty")
	}
	seen := make(map[string]bool)
	for _, domain := range slack.EmailDomains {
		if len(domain) > 253 || seen[domain] {
			return fmt.Errorf("slack email_domains must contain unique lowercase bare domains")
		}
		for _, label := range strings.Split(domain, ".") {
			if !domainLabel.MatchString(label) {
				return fmt.Errorf("slack email_domains must contain unique lowercase bare domains")
			}
		}
		seen[domain] = true
	}
	if cfg.Auth.ActorDomain != "" && (len(slack.EmailDomains) != 1 || !strings.EqualFold(slack.EmailDomains[0], cfg.Auth.ActorDomain)) {
		return fmt.Errorf("slack email_domains must match auth actor_domain")
	}
	interval, err := slack.interval()
	if err != nil {
		return fmt.Errorf("slack every: %w", err)
	}
	if interval <= 0 {
		return fmt.Errorf("slack every must be a positive duration")
	}
	return nil
}
