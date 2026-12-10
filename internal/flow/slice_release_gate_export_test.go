package flow

func MergeReadinessBlocker(e *Engine, sliceID string) string {
	var reason string
	e.View(func(s *State) {
		sl := s.Slices[sliceID]
		d := &decider{s: s, cfg: e.cfg}
		reason = d.mergeReadinessBlocker(sl, s.Items[sl.ItemID], sl.PR.HeadSHA)
	})
	return reason
}
