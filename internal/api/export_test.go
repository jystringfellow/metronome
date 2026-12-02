package api

import (
	"slices"

	"github.com/jystringfellow/metronome/internal/brand"
	"github.com/jystringfellow/metronome/internal/flow"
)

func RoutePatterns(eng *flow.Engine, assets *brand.Assets) []string {
	return slices.Clone(handler(eng, nil, assets).(*routeMux).patterns)
}
