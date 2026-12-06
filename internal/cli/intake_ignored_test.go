package cli

import (
	"strings"
	"testing"
)

func TestDecodeIntakeIgnored(t *testing.T) {
	for _, test := range []struct {
		body  string
		valid bool
	}{
		{`{"items":[]}`, true}, {`{"items":[],"ignored":[]}`, true}, {`{"items":[],"ignored":["AB#1"]}`, true},
		{`{"ignored":["AB#1"]}`, false}, {`{"items":null,"ignored":[]}`, false},
		{`{"items":[],"ignored":[""]}`, false}, {`{"items":[],"ignored":[" x"]}`, false}, {`{"items":[],"ignored":["x\u0085"]}`, false}, {`{"items":[],"ignored":["x","x"]}`, false},
		{`{"items":[{"ref":" x "}],"ignored":["x"]}`, false}, {`{"items":[],"ignored":"x"}`, false}, {`{"items":[],"extra":[]}`, false}, {`{"items":[]} {}`, false},
	} {
		req, err := decodeIntake(strings.NewReader(test.body), "default")
		if (err == nil) != test.valid {
			t.Fatalf("%s: %v", test.body, err)
		}
		if test.valid && strings.Contains(test.body, `"AB#1"`) && (len(req.Ignored) != 1 || req.Ignored[0] != "AB#1") {
			t.Fatal(req)
		}
	}
}
