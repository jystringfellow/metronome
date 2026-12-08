//go:build !unix

package secretenv

import "testing"

func TestHandoffRefusesWithoutUnixPipes(t *testing.T) {
	called := false
	err := Handoff(Snapshot{Entries: map[string]Entry{"EXAMPLE_TOKEN": {Value: "value", Set: true}}}, []string{"metronome", "serve"},
		func() (string, error) { return "metronome", nil },
		func(string, []string, []string) error { called = true; return nil })
	if err != ErrHandoff || called {
		t.Fatalf("handoff returned %v, exec called %v", err, called)
	}
	if _, err := Receive("3:00", nil, nil); err != ErrReceive {
		t.Fatalf("receive returned %v", err)
	}
}
