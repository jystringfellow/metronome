package api_test

import (
	"testing"
	"time"
)

func TestMonkeyDelayedBoardOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name                                         string
		status, wantStatus                           int
		delay                                        time.Duration
		route                                        monkeyRoute
		wrongTicket, failed, unfinished, undelivered bool
		accepted                                     bool
	}{
		{name: "fresh board", status: 200, wantStatus: 200, delay: time.Second, route: monkeyBoardRoute, accepted: true},
		{name: "unchanged board", status: 304, wantStatus: 200, delay: time.Second, route: monkeyBoardRoute, accepted: true},
		{name: "unexpected board failure", status: 500, wantStatus: 200, delay: time.Second, route: monkeyBoardRoute},
		{name: "failure injection", status: 503, wantStatus: 503, route: monkeyBoardRoute, accepted: true},
		{name: "failure cannot match 304", status: 304, wantStatus: 503, delay: time.Second, route: monkeyBoardRoute},
		{name: "immediate injection cannot match 304", status: 304, wantStatus: 200, route: monkeyBoardRoute},
		{name: "other route cannot match 304", status: 304, wantStatus: 200, delay: time.Second, route: monkeyRoute{method: "GET", path: "/v1/events"}},
		{name: "wrong ticket", status: 304, wantStatus: 200, delay: time.Second, route: monkeyBoardRoute, wrongTicket: true},
		{name: "failed request", status: 304, wantStatus: 200, delay: time.Second, route: monkeyBoardRoute, failed: true},
		{name: "unfinished request", status: 304, wantStatus: 200, delay: time.Second, route: monkeyBoardRoute, unfinished: true},
		{name: "undelivered injection", status: 304, wantStatus: 200, delay: time.Second, route: monkeyBoardRoute, undelivered: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := &monkeyServer{}
			entry := server.arm(tc.route, tc.wantStatus, tc.delay)
			entry.ticket, entry.claimed, entry.delivered = "injected", true, !tc.undelivered
			oracle := newMonkeyOracle()
			request := &monkeyRequest{id: "request", ticket: entry.ticket, route: tc.route, status: tc.status, terminal: !tc.unfinished, failed: tc.failed}
			if tc.wrongTicket {
				request.ticket = "unrelated"
			}
			oracle.order = append(oracle.order, request)
			verdict := oracle.judge(server)
			if (len(verdict.findings) == 0) != tc.accepted {
				t.Fatalf("accepted=%t, findings=%+v", tc.accepted, verdict.findings)
			}
			wantExempt := 0
			if tc.accepted && tc.status >= 400 {
				wantExempt = 1
			}
			if len(verdict.exempt) != wantExempt {
				t.Fatalf("exemptions=%d want %d", len(verdict.exempt), wantExempt)
			}
		})
	}
}
