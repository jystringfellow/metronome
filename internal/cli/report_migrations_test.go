package cli

import (
	"bytes"
	"testing"

	"github.com/jystringfellow/metronome/internal/store"
)

func TestReportMigrations(t *testing.T) {
	var out bytes.Buffer
	reportMigrations(&out, []store.AppliedMigration{{From: 3, To: 4, MinReader: 3, Name: "add example notes"}, {From: 4, To: 5, MinReader: 5, Name: "rename example notes"}})
	want := "PostgreSQL schema migrated v3 -> v4: add example notes (minimum reader v3)\nPostgreSQL schema migrated v4 -> v5: rename example notes (minimum reader v5)\n"
	if out.String() != want {
		t.Fatalf("report %q", out.String())
	}
	out.Reset()
	reportMigrations(&out, nil)
	if out.Len() != 0 {
		t.Fatalf("no steps reported %q", out.String())
	}
}
