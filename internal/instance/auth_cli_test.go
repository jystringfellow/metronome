package instance_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/instance"
)

func TestAuthCLISignIn(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fields map[string]any
		valid  bool
	}{
		{"client only", nil, true},
		{"dual flow", map[string]any{"cli_sign_in": "code"}, true},
		{"separate client", map[string]any{"cli_code_client_id": "code-cli"}, true},
		{"same CLI client", map[string]any{"cli_code_client_id": "device-cli"}, true},
		{"audience client", map[string]any{"cli_code_client_id": "metronome", "cli_token": "id_token"}, true},
		{"explicit device", map[string]any{"cli_sign_in": "device"}, true},
		{"board only", map[string]any{"client_id": "", "board_client_id": "board", "board_origin": "https://board.example.com"}, true},
		{"unknown flow", map[string]any{"cli_sign_in": "unknown"}, false},
		{"device with code client", map[string]any{"cli_sign_in": "device", "cli_code_client_id": "code-cli"}, false},
		{"flow without client", map[string]any{"client_id": "", "cli_sign_in": "code"}, false},
		{"device without client", map[string]any{"client_id": "", "cli_sign_in": "device"}, false},
		{"code client without device client", map[string]any{"client_id": "", "cli_code_client_id": "code-cli"}, false},
		{"code scopes", map[string]any{"cli_sign_in": "code", "scopes": []string{"profile"}}, false},
		{"implicit code scopes", map[string]any{"cli_code_client_id": "code-cli", "scopes": []string{"profile"}}, false},
		{"board client collision", map[string]any{"cli_code_client_id": "board", "board_client_id": "board", "board_origin": "https://board.example.com"}, false},
		{"space client", map[string]any{"cli_code_client_id": "code cli"}, false},
		{"control client", map[string]any{"cli_code_client_id": "code\ncli"}, false},
		{"blank hint", map[string]any{"idp_hint": " "}, false},
		{"control hint", map[string]any{"idp_hint": "example\n", "idp_hint_param": "domain_hint"}, false},
		{"orphan param", map[string]any{"idp_hint_param": "domain_hint"}, false},
		{"reserved param", map[string]any{"idp_hint": "example", "idp_hint_param": "state"}, false},
		{"missing param", map[string]any{"idp_hint": "example"}, false},
		{"custom hint", map[string]any{"idp_hint": "example", "idp_hint_param": "domain_hint"}, true},
		{"keycloak hint", map[string]any{"issuer": "https://issuer.example.com/auth/realms/acme", "idp_hint": "example"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := map[string]any{"issuer": "https://issuer.example.com", "audience": "metronome", "actor_claim": "email", "client_id": "device-cli"}
			for k, v := range tc.fields {
				auth[k] = v
			}
			raw, _ := json.Marshal(map[string]any{"version": 1, "auth": auth})
			_, err := instance.Parse(strings.NewReader(string(raw)))
			if (err == nil) != tc.valid {
				t.Fatalf("valid=%t: %v", tc.valid, err)
			}
		})
	}
}
