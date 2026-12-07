package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"time"

	"github.com/jystringfellow/metronome/internal/instance"
)

const httpItemsLimit = 16 << 20

var errHTTPBearerMissing = errors.New("HTTP bearer environment variable is empty or unset")

func (a *app) httpItems(ctx context.Context, args []string) error {
	if len(args) == 0 || args[0] != "items" {
		return usagef("usage: http items --url URL [--token-env NAME] --allow-prefix PREFIX ...")
	}
	fs := newFlags("http items")
	target := fs.String("url", "", "")
	var tokenEnv string
	fs.Func("token-env", "", func(value string) error {
		if !instance.ValidHTTPTokenEnv(value) {
			return usagef("invalid HTTP token environment name")
		}
		tokenEnv = value
		return nil
	})
	var prefixes []string
	fs.Func("allow-prefix", "", func(value string) error {
		prefixes = append(prefixes, value)
		return nil
	})
	if err := parse(fs, args[1:], 0); err != nil {
		return err
	}
	u, err := instance.AllowedHTTPURL(*target, prefixes)
	if err != nil {
		return usagef("%s", err)
	}
	client := *a.client.HTTP
	if client.Timeout <= 0 || client.Timeout > 30*time.Second {
		client.Timeout = 30 * time.Second
	}
	client.Jar = nil
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		allowed, err := instance.AllowedHTTPURL(req.URL.String(), prefixes)
		if err != nil || len(via) >= 10 || (via[len(via)-1].URL.Scheme == "https" && req.URL.Scheme != "https") {
			return fmt.Errorf("HTTP redirect refused by policy")
		}
		req.URL = allowed
		if req.URL.Host != via[0].URL.Host || req.URL.Scheme != via[0].URL.Scheme {
			req.Header.Del("Authorization")
		}
		req.Header.Del("Referer")
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return usagef("invalid HTTP request")
	}
	req.Header.Set("Accept", "application/json")
	var token string
	if tokenEnv != "" {
		token = a.credentials.getenv(tokenEnv)
		if token == "" {
			return errHTTPBearerMissing
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("HTTP fetch from %s failed (request, timeout or redirect policy)", redactSecrets(u.Host, []string{token}))
	}
	defer res.Body.Close()
	host := u.Host
	if res.Request != nil && res.Request.URL != nil {
		host = res.Request.URL.Host
	}
	host = redactSecrets(host, []string{token})
	if res.StatusCode < 200 || res.StatusCode >= 300 || res.StatusCode == http.StatusPartialContent || res.Header.Get("Content-Range") != "" {
		return fmt.Errorf("HTTP fetch from %s returned status %d or a partial response", host, res.StatusCode)
	}
	media, _, err := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		return fmt.Errorf("HTTP fetch from %s did not return application/json", host)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, httpItemsLimit+1))
	if err != nil || len(data) > httpItemsLimit {
		return fmt.Errorf("HTTP body from %s was unreadable, truncated or exceeded 16 MiB", host)
	}
	_, err = a.out.Write(data)
	return err
}
