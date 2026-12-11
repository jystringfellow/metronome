package cli

import (
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/github"
)

func TestReviewPollerMaintainsReviewStatus(t *testing.T) {
	if !(&app{}).reviewPoller(nil, 1, nil, time.Second, nil, nil, nil).ReviewStatus {
		t.Fatal("the GitHub poller does not maintain the review status comment")
	}
}

func TestPollNoticeReportsReviewStatusFailures(t *testing.T) {
	got := pollNotice(github.PollResult{RequiredChecksUnavailable: []string{"acme/app#7"}, ReviewStatusFailures: []string{"acme/app#8", "acme/web#2"}})
	want := "; required-check data unavailable for acme/app#7; review status comment not written on acme/app#8, acme/web#2"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got := pollNotice(github.PollResult{}); got != "" {
		t.Fatal(got)
	}
}
