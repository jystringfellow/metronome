package instance

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestTeamRouteOutcomes(t *testing.T) {
	asked := map[string]bool{"acme/app": true, "acme/other": true, "acme/third": true}
	prs := map[string]bool{"acme/app#1": true, "acme/app#2": true, "acme/app#3": true}
	good := `{"repo":"acme/third","team":"example","channel":"#example","mention":"@example"}`
	body := `{"routes":[{"repo":"ACME/APP","gap":{"reason":"unavailable"}},{"repo":"acme/other","retry":{"reason":"later"}},` + good + `],"pr_routes":[{"pr":"acme/app#1","gap":{"reason":"missing owner"}},{"pr":"acme/app#2","retry":{"reason":"temporary"}}]}`
	routes, byPR, err := ParsePathRouteReport([]byte(body), asked, prs)
	if err != nil || len(routes) != 3 || routes[0].Repo != "acme/app" || routes[0].Gap != "unavailable" || routes[1].Retry != "later" || byPR["acme/app#1"][0].Gap != "missing owner" || byPR["acme/app#2"][0].Retry != "temporary" {
		t.Fatalf("%+v %+v %v", routes, byPR, err)
	}
	if routes, err := ParseRouteReport([]byte(`{"routes":[]}`), asked); err != nil || len(routes) != 0 {
		t.Fatal(routes, err)
	}
	invalid := []string{
		`{"repo":"acme/unknown","gap":{"reason":"x"}}`,
		`{"repo":"acme/app","team":"example","gap":{"reason":"x"}}`,
		`{"repo":"acme/app","gap":{"reason":"x"},"retry":{"reason":"y"}}`,
		`{"repo":"acme/app","gap":{"reason":"x"},"since":"2026-12-03T08:00:00Z"}`,
		`{"repo":"acme/app","gap":{"reason":"x"},"gap":{"reason":"y"}}`,
		`{"repo":"acme/app","gap":{"reason":"x"}},{"repo":"ACME/APP","retry":{"reason":"y"}}`,
	}
	for _, entry := range invalid {
		body := `{"routes":[` + entry + `]}`
		routes, err := ParseRouteReport([]byte(body), asked)
		if routes != nil || err == nil || err.Error() != "invalid team route report" {
			t.Fatalf("accepted %s: %+v %v", body, routes, err)
		}
	}
	for _, entry := range []string{
		`{"pr":"acme/app#4","gap":{"reason":"x"}}`,
		`{"pr":"acme/app#01","gap":{"reason":"x"}}`,
		`{"pr":"acme/app#1","gap":{"reason":"x"},"teams":[]}`,
		`{"pr":"acme/app#1","gap":{"reason":"x"}},{"pr":"acme/app#1","retry":{"reason":"y"}}`,
	} {
		routes, byPR, err := ParsePathRouteReport([]byte(`{"routes":[`+good+`],"pr_routes":[`+entry+`]}`), asked, prs)
		if routes != nil || byPR != nil || err == nil || err.Error() != "invalid team route report" {
			t.Fatalf("accepted %s", entry)
		}
	}
}

func TestTeamOutcomeReasons(t *testing.T) {
	for _, raw := range []string{`"ok"`, `"日本語"`, `"\ufffd"`, `"�"`, `"\ud83d\ude00"`, `"` + strings.Repeat("a", 256) + `"`, `"` + strings.Repeat("é", 128) + `"`} {
		body := `{"repo":"acme/app","gap":{"reason":` + raw + `}}`
		if _, _, ok := DecodeTeamOutcome([]byte(body), "repo"); !ok {
			t.Fatalf("rejected %s", raw)
		}
	}
	for _, raw := range []string{`null`, `1`, `[]`, `{}`, `""`, `" "`, `" x"`, `"x "`, `"x\n"`, `"x\u0085y"`, `"\ud800"`, `"\udfff"`, `"\ud800\ufffd"`, `"` + strings.Repeat("a", 257) + `"`, `"` + strings.Repeat("é", 129) + `"`} {
		body := `{"repo":"acme/app","retry":{"reason":` + raw + `}}`
		if _, _, ok := DecodeTeamOutcome([]byte(body), "repo"); ok {
			t.Fatalf("accepted %s", raw)
		}
		routes, err := ParseRouteReport([]byte(`{"routes":[`+body+`]}`), map[string]bool{"acme/app": true})
		if routes != nil || err == nil || err.Error() != "invalid team route report" {
			t.Fatalf("partial %s", raw)
		}
	}
	for _, reason := range []string{`null`, `{}`, `{"reason":"x","other":"y"}`, `{"reason":"x","reason":"y"}`, `{"Reason":"x"}`} {
		if _, _, ok := DecodeTeamOutcome([]byte(`{"id":"one","gap":`+reason+`}`), "id"); ok {
			t.Fatal(reason)
		}
	}
	raw, _ := json.Marshal("valid")
	raw = append(raw[:1], append([]byte{0xff}, raw[1:]...)...)
	if _, _, ok := DecodeTeamOutcome(append(append([]byte(`{"id":"one","gap":{"reason":`), raw...), []byte(`}}`)...), "id"); ok {
		t.Fatal("invalid UTF-8 accepted")
	}
}
