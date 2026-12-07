package ado

import (
	"fmt"
	"testing"
)

func TestMirrorCreateHoldSurvivesMarkerRecovery(t *testing.T) {
	for _, status := range []int{403, 429} {
		for _, overflow := range []bool{false, true} {
			t.Run(fmt.Sprint(status, "/overflow=", overflow), func(t *testing.T) {
				m, o := newMirrorServer(t), mirrorOptions(t)
				r := mirrorRecord(1, 1, "slice_created")
				if overflow {
					s := mirrorState(t, o)
					s.initMirror(o)
					for i := 0; i < mirrorIssueCap; i++ {
						w := workFor(mirrorRecord(1, i+10, "slice_created"))
						s.issue(w, "create_failed", nil)
					}
					storeMirrorState(t, o, s)
				}
				m.hold = status
				runMirror(t, m, o, r)
				// Another publisher has made the child visible. A successful lookup
				// proves identity, but does not prove create permission recovered.
				m.hold = 0
				other := mirrorOptions(t)
				runMirror(t, m, other, r)
				s := runMirror(t, m, o)
				code := map[int]string{403: "create_forbidden", 429: "create_rate_limited"}[status]
				assertHold := func(s publishState) {
					t.Helper()
					if !hasMirrorIssue(s, workFor(r).key(), code) {
						if _, ok := s.MetronomeHealth.Omitted[issueDigest(workFor(r).key())+"/"+code]; !ok {
							t.Fatal("create hold cleared without a successful create", s.MetronomeHealth)
						}
					}
				}
				assertHold(s)
				assertHold(runMirror(t, m, o, mirrorRecord(2, 1, "claimed")))
				assertHold(runMirror(t, m, o))
				s = runMirror(t, m, o, mirrorRecord(3, 2, "slice_created"))
				if hasMirrorIssue(s, workFor(r).key(), code) {
					t.Fatal("successful create did not clear hold", s.MetronomeHealth)
				}
				if _, ok := s.MetronomeHealth.Omitted[issueDigest(workFor(r).key())+"/"+code]; ok {
					t.Fatal("successful create did not clear omitted hold", s.MetronomeHealth)
				}
			})
		}
	}
}

func TestMirrorCreateHoldAggregateSurvivesIdleHealth(t *testing.T) {
	m, o := newMirrorServer(t), mirrorOptions(t)
	s := mirrorState(t, o)
	s.initMirror(o)
	for i := 0; i < mirrorIssueCap+256; i++ {
		s.issue(workFor(mirrorRecord(1, i+10, "slice_created")), "create_failed", nil)
	}
	w := workFor(mirrorRecord(1, 1, "slice_created"))
	s.createHoldIssue(w, "create_forbidden", nil)
	scope := "scope:" + issueDigest(w.Ref+"/0") + "/create_forbidden"
	if !s.MetronomeHealth.Omitted[scope].CreateHold {
		t.Fatal("fixture did not compact create hold", s.MetronomeHealth)
	}
	storeMirrorState(t, o, s)
	for i := 0; i < 2; i++ {
		s = runMirror(t, m, o)
		if !s.MetronomeHealth.Omitted[scope].CreateHold || m.calls != 0 {
			t.Fatal("idle health erased create hold", s.MetronomeHealth, m.calls)
		}
	}
	s = runMirror(t, m, o, mirrorRecord(1, 2, "slice_created"))
	if _, ok := s.MetronomeHealth.Omitted[scope]; ok {
		t.Fatal("successful create did not clear aggregate hold", s.MetronomeHealth)
	}
}
