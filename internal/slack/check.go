package slack

import (
	"context"
	"fmt"
	"net/mail"
	"slices"
	"strings"
)

type user struct {
	ID              string `json:"id"`
	TeamID          string `json:"team_id"`
	EmailConfirmed  *bool  `json:"is_email_confirmed"`
	Deleted         *bool  `json:"deleted"`
	Bot             *bool  `json:"is_bot"`
	WorkflowBot     *bool  `json:"is_workflow_bot"`
	AppUser         *bool  `json:"is_app_user"`
	Restricted      *bool  `json:"is_restricted"`
	UltraRestricted *bool  `json:"is_ultra_restricted"`
	External        *bool  `json:"is_external"`
	Stranger        *bool  `json:"is_stranger"`
	Profile         struct {
		Email string `json:"email"`
	} `json:"profile"`
}

func allowedEmail(email string, domains []string) bool {
	if strings.Count(email, "@") != 1 || email != strings.ToLower(email) || strings.ContainsAny(email, "\"\\") {
		return false
	}
	parsed, err := mail.ParseAddress(email)
	if err != nil || parsed.Name != "" || parsed.Address != email {
		return false
	}
	_, domain, _ := strings.Cut(email, "@")
	return slices.Contains(domains, domain)
}

func asciiLower(value string) string {
	lowered := []byte(value)
	for index, char := range lowered {
		if char >= 'A' && char <= 'Z' {
			lowered[index] = char + 'a' - 'A'
		}
	}
	return string(lowered)
}

func validSlackID(id string) bool {
	return id != "" && len(id) <= 128 && !strings.ContainsFunc(id, func(char rune) bool {
		return !(char >= 'A' && char <= 'Z' || char >= '0' && char <= '9')
	})
}

func field(report func(string), name string, present, passed bool) bool {
	status := "missing"
	if present {
		status = "received (denied)"
		if passed {
			status = "received (passed)"
		}
	}
	report(name + ": " + status)
	return present && passed
}

func checkUser(report func(string), member *user, email, team string) string {
	if member == nil {
		report("user: missing")
		return "no-user"
	}
	report("user: received")
	passed := true
	check := func(name string, present, matches bool) {
		passed = field(report, name, present, matches) && passed
	}
	check("user.id", member.ID != "", validSlackID(member.ID))
	check("user.team_id", member.TeamID != "", member.TeamID == team)
	check("user.profile.email", member.Profile.Email != "", asciiLower(member.Profile.Email) == asciiLower(email))
	check("user.is_email_confirmed", member.EmailConfirmed != nil, member.EmailConfirmed != nil && *member.EmailConfirmed)
	for _, flag := range []struct {
		name  string
		value *bool
	}{
		{"deleted", member.Deleted}, {"is_bot", member.Bot}, {"is_restricted", member.Restricted},
		{"is_ultra_restricted", member.UltraRestricted},
	} {
		check("user."+flag.name, flag.value != nil, flag.value != nil && !*flag.value)
	}
	for _, flag := range []struct {
		name  string
		value *bool
	}{
		{"is_external", member.External}, {"is_stranger", member.Stranger},
		{"is_workflow_bot", member.WorkflowBot}, {"is_app_user", member.AppUser},
	} {
		if flag.value == nil {
			report("user." + flag.name + ": missing (supplemental)")
		} else {
			check("user."+flag.name, true, !*flag.value)
		}
	}
	if !passed {
		return "identity-denied"
	}
	return ""
}

func (c *Client) Check(ctx context.Context, email string, domains []string, report func(string)) error {
	if !allowedEmail(email, domains) {
		return fmt.Errorf("Slack check requires an exact lowercase email address in slack email_domains")
	}
	team, err := c.workspace(ctx)
	if err != nil {
		return err
	}
	report("auth.test team_id: received (passed)")
	member, err := c.lookup(ctx, email)
	if err != nil {
		return err
	}
	if checkUser(report, member, email, team) != "" {
		return fmt.Errorf("Slack identity gate denied the test recipient; no DM sent")
	}
	fresh, err := c.userInfo(ctx, member.ID)
	if err != nil {
		return err
	}
	report("users.info:")
	passed := checkUser(report, fresh, email, team) == ""
	if !field(report, "users.info recipient match", fresh != nil && fresh.ID != "", fresh != nil && fresh.ID == member.ID) || !passed {
		return fmt.Errorf("Slack identity gate denied the test recipient; no DM sent")
	}
	if err := c.testDM(ctx, member.ID); err != nil {
		return err
	}
	report("test DM: sent and updated")
	return nil
}
