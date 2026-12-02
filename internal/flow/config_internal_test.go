package flow

import (
	"math"
	"math/big"
	"testing"
)

func TestReadyRefillBelow(t *testing.T) {
	defaultLimits := DefaultConfig().Limits
	customLimits := defaultLimits
	customLimits.ReadyRefillBelow = 9
	maxThreshold := new(big.Int).Mul(big.NewInt(math.MaxInt), big.NewInt(6))
	maxThreshold.Div(maxThreshold, big.NewInt(10))

	for _, test := range []struct {
		name   string
		limits Limits
		limit  int
		want   int
	}{
		{"zero", defaultLimits, 0, 6},
		{"default limit", defaultLimits, 10, 6},
		{"eleven", defaultLimits, 11, 6},
		{"twelve", defaultLimits, 12, 7},
		{"twenty", defaultLimits, 20, 12},
		{"configured threshold", customLimits, 10, 9},
		{"scaled overrides configured threshold", customLimits, 12, 7},
		{"max int", defaultLimits, math.MaxInt, int(maxThreshold.Int64())},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := test.limits.readyRefillBelow(test.limit); got <= 0 || got != test.want {
				t.Fatalf("readyRefillBelow(%d) = %d, want %d", test.limit, got, test.want)
			}
		})
	}
}
