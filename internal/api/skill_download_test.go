package api

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

type skillDownloadTransport func(*http.Request) (*http.Response, error)

func (f skillDownloadTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type skillDownloadBody struct {
	io.Reader
	closed bool
	read   int
}

func (b *skillDownloadBody) Read(p []byte) (int, error) {
	n, e := b.Reader.Read(p)
	b.read += n
	return n, e
}
func (b *skillDownloadBody) Close() error { b.closed = true; return nil }

type skillWriterFailure struct{}

func (skillWriterFailure) Write([]byte) (int, error) { return 0, errors.New("writer failed") }

func TestSkillDownloadStreamingCapsAndFailures(t *testing.T) {
	for _, tc := range []struct {
		name, data string
		size       int64
		status     int
		writer     io.Writer
		wantErr    bool
	}{
		{"boundary", "1234", 4, 200, nil, false},
		{"unknown length", "1234", -1, 200, nil, false},
		{"over limit", "12345", -1, 200, nil, true},
		{"false length", "12345", 2, 200, nil, true},
		{"declared over limit", "12345", 5, 200, nil, true},
		{"writer failure", "1234", 4, 200, skillWriterFailure{}, true},
		{"redirect", "private-token", -1, 302, nil, true},
		{"error body", strings.Repeat("private-token", 1000), -1, 500, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := &skillDownloadBody{Reader: strings.NewReader(tc.data)}
			calls := 0
			client := Client{BaseURL: "https://example.com", Token: func(context.Context) (string, error) { return "private-token", nil }, HTTP: &http.Client{Transport: skillDownloadTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.Header.Get("Authorization") != "Bearer private-token" {
					t.Fatal("missing grant")
				}
				return &http.Response{StatusCode: tc.status, Body: body, ContentLength: tc.size, Header: http.Header{"Location": []string{"https://other.example.com"}}, Request: r}, nil
			})}}
			var out bytes.Buffer
			dst := io.Writer(&out)
			if tc.writer != nil {
				dst = tc.writer
			}
			err := client.Download(t.Context(), "/skill", dst, 4)
			if (err != nil) != tc.wantErr || !body.closed || calls != 1 {
				t.Fatal(err, body.closed, calls)
			}
			if tc.status == 200 && body.read > 5 || tc.status != 200 && body.read > 4096 {
				t.Fatal("unbounded read", body.read)
			}
			if err != nil && strings.Contains(err.Error(), "private-token") {
				t.Fatal("credential in error")
			}
		})
	}
}

func TestSkillDownloadHTTPSAndCancellation(t *testing.T) {
	called := false
	client := Client{BaseURL: "http://example.com", Token: func(context.Context) (string, error) { return "secret", nil }, HTTP: &http.Client{Transport: skillDownloadTransport(func(r *http.Request) (*http.Response, error) { called = true; return nil, r.Context().Err() })}}
	if err := client.Download(t.Context(), "/skill", io.Discard, 4); err == nil || called {
		t.Fatal("insecure download attempted")
	}
	client.BaseURL = "https://example.com"
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := client.Download(ctx, "/skill", io.Discard, 4); err == nil {
		t.Fatal("cancelled download succeeded")
	}
}
