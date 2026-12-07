package instance

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
)

func TestTeamRouteOutcomes(t *testing.T) {
	asked := map[string]bool{"acme/app": true, "acme/other": true, "acme/third": true}
	prs := map[string]bool{"acme/app#1": true, "acme/app#2": true, "acme/app#3": true}
	good := `{"repo":"acme/third","team":"example","channel":"#example","mention":"@example"}`
	body := `{"routes":[{"repo":"ACME/APP","gap":{"reason":"unavailable"}},{"repo":"acme/other","retry":{"reason":"later"}},` + good + `],"pr_routes":[{"pr":"acme/app#1","gap":{"reason":"missing owner"}},{"pr":"acme/app#2","retry":{"reason":"temporary"}}]}`
	routes, byPR, err := ParsePathRouteReport([]byte(body), asked, prs)
	if err != nil || len(routes) != 3 || routes[0].Repo != "acme/app" || routes[0].Gap != "unavailable" || routes[1].Retry != "later" || byPR["acme/app#1"].Gap != "missing owner" || byPR["acme/app#2"].Retry != "temporary" {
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

func TestPathRouteOutcomeKinds(t *testing.T) {
	asked := map[string]bool{"acme/app": true}
	prs := map[string]bool{}
	for _, pr := range []string{"acme/app#1", "acme/app#2", "acme/app#3", "acme/app#4"} {
		prs[pr] = true
	}
	kinds := []string{
		`"teams":[{"team":"example","channel":"#example","mention":"@example"}]`,
		`"unroutable":{"reason":"No owning team"}`,
		`"gap":{"reason":"Ownership needs review"}`,
		`"retry":{"reason":"Lookup unavailable"}`,
	}
	var entries []string
	for index, kind := range kinds {
		entries = append(entries, `{"pr":"acme/app#`+strconv.Itoa(index+1)+`",`+kind+`}`)
	}
	_, routes, err := ParsePathRouteReport([]byte(`{"routes":[],"pr_routes":[`+strings.Join(entries, ",")+`]}`), asked, prs)
	if err != nil || len(routes) != 4 || len(routes["acme/app#1"].Teams) != 1 || routes["acme/app#2"].Unroutable == nil || routes["acme/app#3"].Gap != "Ownership needs review" || routes["acme/app#4"].Retry != "Lookup unavailable" {
		t.Fatalf("combined outcomes: %+v, %v", routes, err)
	}
	for _, left := range kinds {
		for _, right := range kinds {
			for _, body := range []string{
				`{"routes":[],"pr_routes":[{"pr":"acme/app#1",` + left + `,` + right + `}]}`,
				`{"routes":[],"pr_routes":[{"pr":"acme/app#1",` + left + `},{"pr":"acme/app#1",` + right + `}]}`,
			} {
				repos, routes, err := ParsePathRouteReport([]byte(body), asked, prs)
				if repos != nil || routes != nil || err == nil || err.Error() != "invalid team route report" {
					t.Fatalf("accepted mixed or duplicate outcomes %s: %+v %+v %v", body, repos, routes, err)
				}
			}
		}
	}
}
