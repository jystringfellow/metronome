package cli

import (
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/api"
)

func TestMCPHoldAfterCloseStartsNoRenewal(t *testing.T) {
	t.Parallel()
	s := &mcpSession{app: &app{}, every: time.Minute, runs: map[string]*heldRun{}}
	s.stopAll()
	s.hold(brief{Brief: api.Brief{Claim: briefClaim{RunID: "R1", LeaseUntil: time.Now().Add(15 * time.Minute)}}})
	if _, err := s.held("R1"); err == nil {
		t.Fatal("a claim finishing after the session closed is held and renewed")
	}
}
