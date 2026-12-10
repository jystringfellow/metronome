package instance

import (
	"slices"
	"strings"
	"testing"
)

func TestRegisteredCommandCancel(t *testing.T) {
	for _, tc := range []struct {
		name, kind, cancel, field string
	}{
		{"dispatch", "dispatch", `["acme-cancel","--task"]`, ""},
		{"unset", "dispatch", ``, ""},
		{"intake", "intake", `["acme-cancel"]`, "commands[0].cancel"},
		{"empty-executable", "dispatch", `[""]`, "commands[0].cancel"},
		{"empty-argv", "dispatch", `[]`, "commands[0].cancel"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cancel := ""
			if tc.cancel != "" {
				cancel = `,"cancel":` + tc.cancel
			}
			body := `{"version":1,"actor":"example","commands":[{"name":"worker","kind":"` + tc.kind + `","command":["acme-submit"]` + cancel + `}]}`
			cfg, err := ParseWith([]byte(body))
			if tc.field != "" {
				if err == nil || !strings.Contains(err.Error(), "cancel") {
					t.Fatalf("accepted invalid cancel: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			registry, err := cfg.LoopPolicy(nil)
			if err != nil {
				t.Fatal(err)
			}
			cmd, err := registry.Resolve("default", "build", "dispatch", "worker", nil)
			if err != nil {
				t.Fatal(err)
			}
			want := []string(nil)
			if tc.cancel != "" {
				want = []string{"acme-cancel", "--task"}
			}
			if !slices.Equal(cmd.Cancel, want) {
				t.Fatalf("Resolve cancel = %q, want %q", cmd.Cancel, want)
			}
		})
	}
}
