package slack

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func TestCheckSlackIdentityAndDM(t *testing.T) {
	const address = "pat@example.com"
	const token = "test-slack-token"
	const member = `"id":"U123","team_id":"T123","profile":{"email":"pat@example.com"},"is_email_confirmed":true,"deleted":false,"is_bot":false,"is_restricted":false,"is_ultra_restricted":false`
	for _, tc := range []struct {
		name, email, old, replacement, expected string
	}{
		{name: "eligible", email: address, expected: "test DM: sent and updated"},
		{name: "unicode uppercase input", email: "pat.K@example.com", expected: "exact lowercase email address"},
		{name: "uppercase input", email: "Pat@example.com", expected: "exact lowercase email address"},
		{name: "display name", email: "pat <pat@example.com>", expected: "exact lowercase email address"},
		{name: "outside domain", email: "pat@example.net", expected: "exact lowercase email address"},
		{"no user", address, member, "", "user: missing"},
		{"unconfirmed", address, `"is_email_confirmed":true`, `"is_email_confirmed":false`, "user.is_email_confirmed: received (denied)"},
		{"missing confirmation", address, `"is_email_confirmed":true,`, "", "user.is_email_confirmed: missing"},
		{"null confirmation", address, `"is_email_confirmed":true`, `"is_email_confirmed":null`, "user.is_email_confirmed: missing"},
		{"guest", address, `"is_restricted":false`, `"is_restricted":true`, "user.is_restricted: received (denied)"},
		{"single-channel guest", address, `"is_ultra_restricted":false`, `"is_ultra_restricted":true`, "user.is_ultra_restricted: received (denied)"},
		{"bot", address, `"is_bot":false`, `"is_bot":true`, "user.is_bot: received (denied)"},
		{"deleted", address, `"deleted":false`, `"deleted":true`, "user.deleted: received (denied)"},
		{"membership ambiguous", address, `"is_bot":false,`, "", "user.is_bot: missing"},
		{"different workspace", address, `"T123"`, `"T456"`, "user.team_id: received (denied)"},
		{"missing workspace", address, `"team_id":"T123",`, "", "user.team_id: missing"},
		{"multiple recipients", address, `"id":"U123"`, `"id":"U123,U456"`, "user.id: received (denied)"},
		{"stranger", address, `"is_bot":false`, `"is_bot":false,"is_stranger":true`, "user.is_stranger: received (denied)"},
		{"external member", address, `"is_bot":false`, `"is_bot":false,"is_stranger":false,"is_external":true`, "user.is_external: received (denied)"},
		{"workflow bot", address, `"is_bot":false`, `"is_bot":false,"is_workflow_bot":true`, "user.is_workflow_bot: received (denied)"},
		{"app user", address, `"is_bot":false`, `"is_bot":false,"is_app_user":true`, "user.is_app_user: received (denied)"},
		{"mismatched email", address, `"pat@example.com"`, `"other@example.com"`, "user.profile.email: received (denied)"},
		{"mixed case response", address, `"pat@example.com"`, `"Pat@Example.COM"`, "test DM: sent and updated"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := make(chan string, 6)
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls <- r.URL.Path
				if r.Header.Get("Authorization") != "Bearer "+token {
					t.Error("missing bot authorization")
				}
				switch r.URL.Path {
				case "/auth.test":
					fmt.Fprint(w, `{"ok":true,"team_id":"T123"}`)
				case "/users.lookupByEmail":
					if r.Method != http.MethodGet || r.URL.Query().Get("email") != address || len(r.URL.Query()) != 1 {
						t.Error("lookup did not contain only the candidate address")
					}
					if tc.name == "no user" {
						fmt.Fprint(w, `{"ok":false,"error":"users_not_found"}`)
					} else {
						fmt.Fprintf(w, `{"ok":true,"user":{%s}}`, strings.Replace(member, tc.old, tc.replacement, 1))
					}
				case "/users.info":
					if r.Method != http.MethodGet || r.URL.Query().Get("user") != "U123" {
						t.Error("users.info did not verify the looked-up recipient")
					}
					fmt.Fprintf(w, `{"ok":true,"user":{%s}}`, member)
				case "/conversations.open", "/chat.postMessage", "/chat.update":
					var data map[string]any
					if err := json.NewDecoder(r.Body).Decode(&data); err != nil || r.Method != http.MethodPost {
						t.Error("invalid Slack write", err)
					}
					switch r.URL.Path {
					case "/conversations.open":
						if len(data) != 1 || data["users"] != "U123" {
							t.Error("expected one DM recipient")
						}
						fmt.Fprint(w, `{"ok":true,"channel":{"id":"D123"}}`)
					case "/chat.postMessage":
						if len(data) != 4 || data["text"] != "Metronome Slack test message." || data["channel"] != "D123" || data["unfurl_links"] != false || data["unfurl_media"] != false {
							t.Error("expected only a generic message without previews")
						}
						fmt.Fprint(w, `{"ok":true,"channel":"D123","ts":"123.45"}`)
					case "/chat.update":
						if len(data) != 6 || data["text"] != "Metronome Slack test message (updated)." || data["channel"] != "D123" || data["ts"] != "123.45" || data["unfurl_links"] != false || data["unfurl_media"] != false {
							t.Error("test did not edit the original DM")
						}
						fmt.Fprint(w, `{"ok":true,"channel":"D123","ts":"123.45"}`)
					}
				default:
					t.Error("unexpected Slack method", r.URL.Path)
				}
			}))
			defer server.Close()
			client := New(token)
			client.base, client.http.Transport = server.URL, server.Client().Transport
			var report []string
			err := client.Check(t.Context(), tc.email, []string{"example.com"}, func(line string) { report = append(report, line) })
			delivered := tc.expected == "test DM: sent and updated"
			if (err == nil) != delivered {
				t.Fatalf("unexpected result: %v", err)
			}
			output := strings.Join(report, "\n") + fmt.Sprint(err)
			if !strings.Contains(output, tc.expected) || strings.Contains(output, address) || strings.Contains(output, token) || strings.Contains(output, "T123") {
				t.Fatal("diagnostic omitted the field status or leaked identity details")
			}
			var want []string
			if tc.expected != "exact lowercase email address" {
				want = []string{"/auth.test", "/users.lookupByEmail"}
			}
			if delivered {
				want = append(want, "/users.info", "/conversations.open", "/chat.postMessage", "/chat.update")
			}
			close(calls)
			var got []string
			for call := range calls {
				got = append(got, call)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("got Slack calls %v, want %v", got, want)
			}
		})
	}
}

func TestCheckUserMatchesProfileEmailIgnoringASCIICase(t *testing.T) {
	eligible := func(email string) *user {
		confirmed, no := true, false
		member := &user{ID: "U123", TeamID: "T123", EmailConfirmed: &confirmed, Deleted: &no, Bot: &no, Restricted: &no, UltraRestricted: &no}
		member.Profile.Email = email
		return member
	}
	for _, tc := range []struct {
		name, profile, want string
	}{
		{"exact", "kris@example.com", ""},
		{"mixed case", "Kris@Example.com", ""},
		{"upper case", "KRIS@EXAMPLE.COM", ""},
		{"kelvin sign", "\u212aris@example.com", "identity-denied"},
		{"long s", "kri\u017f@example.com", "identity-denied"},
		{"different local part", "Kristen@example.com", "identity-denied"},
		{"different domain", "Kris@Example.net", "identity-denied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := checkUser(func(string) {}, eligible(tc.profile), "kris@example.com", "T123"); got != tc.want {
				t.Fatalf("checkUser = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCheckSlackProtocolFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
		status           int
	}{
		{"rate limited", "private Slack response", "retry after 15 seconds", 429},
		{"redirect", "private Slack response", "HTTP 307", 307},
		{"error", `{"ok":false,"error":"private Slack response"}`, "API rejected", 200},
		{"org only", `{"ok":true,"enterprise_id":"private Slack response"}`, "team_id missing", 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/auth.test" {
					t.Error("request escaped auth.test")
				}
				w.Header().Set("Retry-After", "15")
				w.Header().Set("Location", "/another-path")
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			defer server.Close()
			client := New("test-slack-token")
			client.base, client.http.Transport = server.URL, server.Client().Transport
			err := client.Check(t.Context(), "pat@example.com", []string{"example.com"}, func(string) {})
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "private Slack response") {
				t.Fatalf("unexpected protocol result: %v", err)
			}
		})
	}
}
