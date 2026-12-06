package oidctest

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestAuthorizeRedirect(t *testing.T) {
	issuer := New(t)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	get := func() *http.Response {
		t.Helper()
		response, err := client.Get(issuer.URL + "/authorize?state=example")
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		return response
	}
	if response := get(); response.StatusCode != http.StatusNoContent {
		t.Fatalf("without a hook: %d, want 204", response.StatusCode)
	}
	var seen url.Values
	issuer.Authorize = func(query url.Values) { seen = query }
	issuer.AuthorizeRedirect = func(query url.Values) string {
		if query.Get("state") != "example" {
			return ""
		}
		return "https://example.com/callback?state=example&code=example-code"
	}
	response := get()
	if response.StatusCode != http.StatusFound || response.Header.Get("Location") != "https://example.com/callback?state=example&code=example-code" {
		t.Fatalf("redirect: %d %q", response.StatusCode, response.Header.Get("Location"))
	}
	if seen.Get("state") != "example" {
		t.Fatalf("Authorize did not see the query: %v", seen)
	}
	issuer.AuthorizePage = func(query url.Values) bool { return query.Get("state") == "example" }
	page, err := client.Get(issuer.URL + "/authorize?state=example")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(page.Body)
	page.Body.Close()
	if err != nil || page.StatusCode != http.StatusOK || !strings.HasPrefix(page.Header.Get("Content-Type"), "text/html") ||
		!strings.Contains(string(body), `<meta http-equiv="refresh" content="0;url=https://example.com/callback?state=example&amp;code=example-code">`) {
		t.Fatalf("page: %d %q %s (%v)", page.StatusCode, page.Header.Get("Content-Type"), body, err)
	}
	issuer.AuthorizePage = nil
	issuer.AuthorizeRedirect = func(url.Values) string { return "" }
	if response := get(); response.StatusCode != http.StatusNoContent {
		t.Fatalf("empty redirect: %d, want 204", response.StatusCode)
	}
}
