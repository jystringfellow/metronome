package api

import (
	"reflect"
	"slices"

	"github.com/jystringfellow/metronome/internal/brand"
	"github.com/jystringfellow/metronome/internal/flow"
)

func StoredBoardSessionFields(s *Service) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, session := range s.sessions {
		var names []string
		for _, field := range reflect.VisibleFields(reflect.TypeOf(session)) {
			if !field.Anonymous {
				names = append(names, field.Name)
			}
		}
		return names
	}
	return nil
}

func RoutePatterns(eng *flow.Engine, assets *brand.Assets) []string {
	return slices.Clone(handler(eng, nil, assets, nil, newReviewReadStore()).(*routeMux).patterns)
}
