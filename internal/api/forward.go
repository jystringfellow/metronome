package api

import (
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"time"
)

const (
	// forwardedHeader marks a request a standby already forwarded, so two
	// standbys that briefly disagree about the writer cannot bounce it forever.
	forwardedHeader = "X-Metronome-Forwarded"
	// unavailableHeader marks the 503 a writer answers while it starts, stops or
	// is fenced. A forwarding standby holds such a request for the next writer
	// instead of passing the 503 on.
	unavailableHeader = "X-Metronome-Unavailable"
	// replayLimit bounds the request body a standby buffers so it can replay the
	// request when the writer changes mid-switch.
	replayLimit = 1 << 20
)

var errWriterUnavailable = errors.New("writer unavailable")

// SetWriterURL records where the current writer serves HTTP, as published by
// the writer under its lock. An empty value means no writer is known, and a
// standby holds requests as it did before forwarding existed.
func (s *Service) SetWriterURL(raw string) {
	s.writerMu.Lock()
	defer s.writerMu.Unlock()
	if raw == s.writer {
		return
	}
	s.writer = raw
	if s.writerChanged != nil {
		close(s.writerChanged)
		s.writerChanged = nil
	}
}

func (s *Service) writerSnapshot() (string, <-chan struct{}) {
	s.writerMu.Lock()
	defer s.writerMu.Unlock()
	if s.writerChanged == nil {
		s.writerChanged = make(chan struct{})
	}
	return s.writer, s.writerChanged
}

func (s *Service) forwardTransport() *http.Transport {
	s.forwardOnce.Do(func() {
		s.forwardRT = &http.Transport{
			DialContext:         (&net.Dialer{Timeout: 2 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			MaxIdleConnsPerHost: 16,
			IdleConnTimeout:     90 * time.Second,
		}
	})
	return s.forwardRT
}

func isDialError(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}

// holdOrForward serves a request that reaches a process that is not the writer.
// It forwards the request to the advertised writer and, while there is none or
// the writer is switching, holds it until this process becomes ready or the
// hold expires. It reports whether the caller should now serve the request.
func (s *Service) holdOrForward(w http.ResponseWriter, r *http.Request, hold time.Duration, wake <-chan struct{}) bool {
	timer := time.NewTimer(hold)
	defer timer.Stop()
	var body []byte
	replayable := false
	prepared := false
	for {
		writer, changed := s.writerSnapshot()
		var again <-chan time.Time
		if writer != "" && r.Header.Get(forwardedHeader) == "" {
			if target, err := url.Parse(writer); err == nil {
				if !prepared {
					prepared = true
					replayable = true
					if r.Body != nil && r.Body != http.NoBody {
						if r.ContentLength < 0 || r.ContentLength > replayLimit {
							replayable = false
						} else if body, err = io.ReadAll(r.Body); err != nil {
							w.WriteHeader(http.StatusBadRequest)
							return false
						} else {
							// Restore the drained body so a request served locally after takeover keeps it.
							r.Body = io.NopCloser(bytes.NewReader(body))
							r.ContentLength = int64(len(body))
						}
					}
				}
				if s.forward(w, r, target, body, replayable) {
					return false
				}
			}
			// The writer refused or is gone. Try again shortly in case it comes back
			// at the same address, and at once if a different one is advertised.
			again = time.After(200 * time.Millisecond)
		}
		select {
		case <-r.Context().Done():
			return false
		case <-timer.C:
			writeStarting(w)
			return false
		case <-wake:
			return true
		case <-changed:
		case <-again:
		}
	}
}

// forward proxies r to target. It reports false when nothing was written and
// the request should be held and retried.
func (s *Service) forward(w http.ResponseWriter, r *http.Request, target *url.URL, body []byte, replayable bool) bool {
	retry := false
	proxy := &httputil.ReverseProxy{
		Transport: s.forwardTransport(),
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Host = pr.In.Host
			pr.Out.Header["X-Forwarded-For"] = slices.Clone(pr.In.Header["X-Forwarded-For"])
			pr.SetXForwarded()
			for _, name := range []string{"X-Forwarded-Host", "X-Forwarded-Proto"} {
				if values, ok := pr.In.Header[name]; ok {
					pr.Out.Header[name] = slices.Clone(values)
				}
			}
			pr.Out.Header.Set(forwardedHeader, "1")
		},
		ModifyResponse: func(resp *http.Response) error {
			if replayable && resp.StatusCode == http.StatusServiceUnavailable && resp.Header.Get(unavailableHeader) != "" {
				return errWriterUnavailable
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if replayable && (errors.Is(err, errWriterUnavailable) || isDialError(err)) {
				retry = true
				return
			}
			if r.Context().Err() == nil {
				writeStarting(w)
			}
		},
	}
	out := r
	if replayable {
		out = r.Clone(r.Context())
		out.Body = http.NoBody
		if body != nil {
			out.Body = io.NopCloser(bytes.NewReader(body))
		}
	}
	proxy.ServeHTTP(w, out)
	return !retry
}
