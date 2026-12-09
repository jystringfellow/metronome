package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/oidc"
)

type Client struct {
	BaseURL       string
	Actor         string
	HTTP          *http.Client
	Token         func(context.Context) (string, error)
	ExplicitActor bool
}

type StatusError struct {
	Code int
	Err  error
}

func (e *StatusError) Error() string { return e.Err.Error() }
func (e *StatusError) Unwrap() error { return e.Err }

func (c *Client) Get(ctx context.Context, path string, out any) error {
	return c.do(ctx, http.MethodGet, path, "", nil, out)
}

func (c *Client) Post(ctx context.Context, path, requestID string, body, out any) error {
	return c.do(ctx, http.MethodPost, path, requestID, body, out)
}

func validateRequestPath(method, path string) error {
	for _, segment := range strings.Split(path, "/") {
		if strings.Contains(segment, "#") {
			return fmt.Errorf("unescaped # in request path segment %q", segment)
		}
	}
	if method != http.MethodGet {
		if before, after, found := strings.Cut(path, "?"); found {
			segment := before[strings.LastIndex(before, "/")+1:]
			first, _, _ := strings.Cut(after, "/")
			return fmt.Errorf("unescaped ? in request path segment %q", segment+"?"+first)
		}
	}
	return nil
}

func (c *Client) do(ctx context.Context, method, path, requestID string, body, out any) error {
	if err := validateRequestPath(method, path); err != nil {
		return err
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.BaseURL, "/")+path, rd)
	if err != nil {
		return err
	}
	var token string
	if c.Token != nil {
		token, err = c.Token(ctx)
		if err != nil {
			return err
		}
	}
	if token == "" || c.ExplicitActor {
		req.Header.Set(HeaderActor, c.Actor)
	}
	if token != "" {
		if !oidc.SecureURL(req.URL.String()) {
			return fmt.Errorf("refusing to send credentials to %s without HTTPS", req.URL.Host)
		}
		if strings.ContainsAny(token, " \t\r\n") {
			return errors.New("invalid bearer token format")
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if requestID != "" {
		req.Header.Set(HeaderRequestID, requestID)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	if token != "" {
		safe := *hc
		safe.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		hc = &safe
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		if err == nil {
			var fe flow.Error
			if json.Unmarshal(data, &fe) == nil && fe.Code != "" {
				err = &fe
			} else if token != "" {
				err = fmt.Errorf("%s %s: HTTP %d", method, path, resp.StatusCode)
			} else {
				err = fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(data)))
			}
			if c.Token != nil && token == "" && resp.StatusCode == http.StatusUnauthorized {
				err = fmt.Errorf("%w; run: metronome login --server %s", err, c.BaseURL)
			}
			if token != "" && strings.Contains(err.Error(), token) {
				err = errors.New(strings.ReplaceAll(err.Error(), token, "[REDACTED]"))
			}
		}
		return &StatusError{Code: resp.StatusCode, Err: err}
	}
	if err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(data, out)
}

// Download streams a bounded binary response and refuses all redirects, even
// without credentials. It never includes a remote error body in diagnostics.
func (c *Client) Download(ctx context.Context, path string, dst io.Writer, limit int64) error {
	if limit <= 0 || limit == 1<<63-1 {
		return errors.New("invalid download limit")
	}
	if err := validateRequestPath(http.MethodGet, path); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(c.BaseURL, "/")+path, nil)
	if err != nil {
		return errors.New("invalid download URL")
	}
	token := ""
	if c.Token != nil {
		token, err = c.Token(ctx)
		if err != nil {
			return err
		}
	}
	if token == "" || c.ExplicitActor {
		req.Header.Set(HeaderActor, c.Actor)
	}
	if token != "" {
		if !oidc.SecureURL(req.URL.String()) {
			return errors.New("refusing download credentials without HTTPS")
		}
		if strings.ContainsAny(token, " \t\r\n") {
			return errors.New("invalid bearer token format")
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	safe := *hc
	safe.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := safe.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("skill download failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return &StatusError{Code: resp.StatusCode, Err: fmt.Errorf("skill download: HTTP %d", resp.StatusCode)}
	}
	if resp.ContentLength > limit {
		return errors.New("skill download exceeds limit")
	}
	n, err := io.Copy(dst, io.LimitReader(resp.Body, limit+1))
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("skill download stream failed")
	}
	if n > limit {
		return errors.New("skill download exceeds limit")
	}
	return nil
}
