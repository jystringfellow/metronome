package cli

import (
	"strings"
	"testing"
)

func TestTeamDeliveryOutcomes(t *testing.T) {
	issued := map[string]bool{"one": true, "two": true, "three": true}
	for _, version := range []int{1, 2} {
		delivered := `"one"`
		if version == 2 {
			delivered = `{"id":"one","thread":"example-thread"}`
		}
		body := `{"delivered":[{"id":"three","retry":{"reason":"later"}},` + delivered + `,{"id":"two","gap":{"reason":"no owner"}}]}`
		report, ok := parseTeamDeliveryReport([]byte(body), issued, version)
		if !ok || len(report.delivered) != 1 || report.gaps["two"] != "no owner" || report.retries["three"] != "later" {
			t.Fatalf("version %d: %+v %v", version, report, ok)
		}
	}
	for _, version := range []int{1, 2} {
		for _, body := range []string{
			`{"delivered":[]}`, `{"delivered":null}`, `{"delivered":[{"id":"one","gap":{"reason":"x"}}]}`,
			`{"delivered":[{"id":"unknown","retry":{"reason":"x"}}]}`,
			`{"delivered":[{"id":"one","gap":{"reason":"x"}},{"id":"one","retry":{"reason":"y"}}]}`,
			`{"delivered":[{"id":"one","gap":{"reason":"x"},"thread":"t"}]}`,
			`{"delivered":[{"id":"one","gap":{"reason":"x"},"retry":{"reason":"y"}}]}`,
			`{"delivered":[{"id":"one","id":"one","gap":{"reason":"x"}}]}`,
			`{"delivered":[{"id":"one","gap":{"reason":"x"},"other":true}]}`,
			`{"delivered":[{"id":"one","gap":{"reason":"x"}}],"extra":1}`,
			`{"delivered":[{"id":"one","gap":{"reason":"x"}}],"delivered":[]}`,
			`{"delivered":[{"id":"one","gap":{"reason":"x"}}]} {}`,
		} {
			report, ok := parseTeamDeliveryReport([]byte(body), issued, version)
			if ok || report.delivered != nil || report.gaps != nil || report.retries != nil {
				t.Fatalf("v%d accepted or partial: %s", version, body)
			}
		}
		for _, reason := range []string{`null`, `{}`, `{"reason":""}`, `{"reason":" x"}`, `{"reason":"x "}`, `{"reason":"x\n"}`, `{"reason":"\ud800"}`, `{"reason":"x","reason":"y"}`, `{"reason":"x","extra":1}`, `{"reason":"` + strings.Repeat("a", 257) + `"}`} {
			if _, ok := parseTeamDeliveryReport([]byte(`{"delivered":[{"id":"one","gap":`+reason+`}]}`), map[string]bool{"one": true}, version); ok {
				t.Fatalf("reason %s", reason)
			}
		}
	}
	for _, entry := range []string{`{"id":"one"}`, `{"id":"one","thread":"t"}`} {
		if _, ok := parseTeamDeliveryReport([]byte(`{"delivered":[`+entry+`]}`), map[string]bool{"one": true}, 1); ok {
			t.Fatal(entry)
		}
	}
	if _, ok := parseTeamDeliveryReport([]byte(`{"delivered":["one"]}`), map[string]bool{"one": true}, 2); ok {
		t.Fatal("v2 string accepted")
	}
	for _, entry := range []string{`{"id":"one"}`, `{"thread":"t","id":"one"}`} {
		if _, ok := parseTeamDeliveryReport([]byte(`{"delivered":[`+entry+`]}`), map[string]bool{"one": true}, 2); !ok {
			t.Fatal(entry)
		}
	}
	if _, ok := parseTeamDeliveryReport([]byte(strings.Repeat(" ", maxNotifyReport)), nil, 1); ok {
		t.Fatal("oversize accepted")
	}
}
