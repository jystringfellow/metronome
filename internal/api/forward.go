package api

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/http/httputil"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jystringfellow/metronome/internal/flow"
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
	// heldBodyLimit bounds how many buffered bodies a standby keeps at once, so
	// unauthenticated clients cannot hold replayLimit bytes each without bound.
	// A request past the limit is streamed to the writer unbuffered, so it is
	// served but cannot be replayed.
	heldBodyLimit = 32
	// bodyReadTimeout bounds how long a standby waits for a body it buffers.
	bodyReadTimeout = 10 * time.Second
	// forwardAttemptTimeout bounds one forward until the writer's response
	// headers arrive. It exceeds the slowest writer handler (the dispatcher
	// cancel wait), so a live writer is not abandoned and replayed.
	forwardAttemptTimeout = 15 * time.Second
)

var (
	errWriterUnavailable = errors.New("writer unavailable")
	errWriterSwitched    = errors.New("writer switched while forwarding")
	errAttemptTimeout    = errors.New("forward attempt timed out")
	errHoldExpired       = errors.New("standby hold expired")
)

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
			DialContext:           (&net.Dialer{Timeout: 2 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			MaxIdleConnsPerHost:   16,
			IdleConnTimeout:       90 * time.Second,
			ResponseHeaderTimeout: forwardAttemptTimeout,
		}
	})
	return s.forwardRT
}

func (s *Service) acquireHeldBody() bool {
	s.heldOnce.Do(func() {
		limit := s.heldLimit
		if limit <= 0 {
			limit = heldBodyLimit
		}
		s.heldBodies = make(chan struct{}, limit)
	})
	select {
	case s.heldBodies <- struct{}{}:
		return true
	default:
		return false
	}
}

func (s *Service) releaseHeldBody() { <-s.heldBodies }

// replaySafe reports whether a request may be sent again after an attempt whose
// outcome is unknown. Only methods that do not change state and requests that
// carry an Idempotency-Key, the only key the writer deduplicates on, qualify.
func replaySafe(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
		return true
	}
	return r.Header.Get(HeaderRequestID) != ""
}

// writeOutcomeUnknown answers a non-idempotent request whose forward failed
// after the request was sent: the writer may have committed it, so it is not
// replayed and the client is told the outcome is unknown. There is no
// Retry-After and no unavailableHeader, which both promise nothing happened.
func writeOutcomeUnknown(w http.ResponseWriter) {
	writeJSON(w, http.StatusBadGateway, flow.Error{Code: "bad_gateway", Message: "the writer did not answer after receiving the request; it may have been applied"})
}

func isDialError(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}

// isBrokenConn reports a transport failure from a writer that went away
// before answering: a reset, EOF or closed idle connection, or a timeout.
func isBrokenConn(err error) bool {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.EPIPE) {
		return true
	}
	var timeout net.Error
	if errors.As(err, &timeout) && timeout.Timeout() {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "server closed idle connection") || strings.Contains(msg, "connection reset")
}

// holdOrForward serves a request that reaches a process that is not the writer.
// It forwards the request to the advertised writer and, while there is none or
// the writer is switching, holds it until this process becomes ready or the
// hold expires. It reports whether the caller should now serve the request.
func (s *Service) holdOrForward(w http.ResponseWriter, r *http.Request, hold time.Duration, wake <-chan struct{}) bool {
	deadline := time.Now().Add(hold)
	timer := time.NewTimer(hold)
	defer timer.Stop()
	var body []byte
	replayable := false
	prepared := false
	for {
		select {
		case <-wake:
			return true
		default:
		}
		writer, changed := s.writerSnapshot()
		var again <-chan time.Time
		// A zero hold leaves no time for an attempt to finish, so it never forwards.
		if writer != "" && hold > 0 && r.Header.Get(forwardedHeader) == "" {
			if target, err := url.Parse(writer); err == nil {
				if !prepared {
					prepared = true
					replayable = true
					if r.Body != nil && r.Body != http.NoBody {
						// A body that cannot be buffered, or arrives while every buffer
						// slot is taken, is streamed to the writer once: served, but not
						// replayable.
						if r.ContentLength < 0 || r.ContentLength > replayLimit || !s.acquireHeldBody() {
							replayable = false
						} else {
							defer s.releaseHeldBody()
							readTimeout := s.bodyTimeout
							if readTimeout <= 0 {
								readTimeout = bodyReadTimeout
							}
							rc := http.NewResponseController(w)
							_ = rc.SetReadDeadline(time.Now().Add(readTimeout))
							body, err = io.ReadAll(r.Body)
							if err != nil {
								// The deadline stays expired: net/http drains an unread body before
								// it writes the response, and without it that drain would wait on
								// the stalled client forever.
								switch {
								// Checked before the context: net/http cancels the request context on
								// any connection read error, a timeout included.
								case errors.Is(err, os.ErrDeadlineExceeded):
									// A slow client is told to retry, not that its request is malformed.
									writeStarting(w)
								case r.Context().Err() != nil:
								default:
									w.WriteHeader(http.StatusBadRequest)
								}
								return false
							}
							_ = rc.SetReadDeadline(time.Time{})
							// Restore the drained body so a request served locally after takeover keeps it.
							r.Body = io.NopCloser(bytes.NewReader(body))
							r.ContentLength = int64(len(body))
						}
					}
				}
				if s.forward(w, r, target, body, replayable, wake, changed, deadline) {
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
// the request should be held and retried. Until the writer's response headers
// arrive, the attempt is abandoned when this process becomes the writer,
// another writer is advertised, the attempt times out or the hold expires.
func (s *Service) forward(w http.ResponseWriter, r *http.Request, target *url.URL, body []byte, replayable bool, wake, changed <-chan struct{}, deadline time.Time) bool {
	ctx, cancel := context.WithCancelCause(r.Context())
	defer cancel(nil)
	var mu sync.Mutex
	responded := false
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		attempt := time.NewTimer(forwardAttemptTimeout)
		defer attempt.Stop()
		expiry := time.NewTimer(time.Until(deadline))
		defer expiry.Stop()
		var cause error
		for cause == nil {
			select {
			case <-stop:
				return
			case <-ctx.Done():
				return
			case <-wake:
				// Only this process becoming the writer switches writers. A process
				// that stops, drains or is fenced leaves a forward to a healthy
				// writer to finish within its hold.
				if s.becameWriter() {
					cause = errWriterSwitched
				}
				wake = nil
			case <-changed:
				cause = errWriterSwitched
			case <-attempt.C:
				cause = errAttemptTimeout
			case <-expiry.C:
				cause = errHoldExpired
			}
		}
		mu.Lock()
		defer mu.Unlock()
		if !responded {
			cancel(cause)
		}
	}()

	// sent is set once any byte of the request may have reached the writer. Until
	// then a failed attempt provably changed nothing and is safe to try again.
	var sent atomic.Bool
	retry := false
	proxy := &httputil.ReverseProxy{
		Transport: s.forwardTransport(),
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Host = pr.In.Host
			// SetXForwarded appends this hop's client address, so a writer that
			// trusts the standby keys on the real client rather than the standby.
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
			mu.Lock()
			responded = true
			mu.Unlock()
			if ctx.Err() != nil {
				return context.Cause(ctx)
			}
			if replayable && resp.StatusCode == http.StatusServiceUnavailable && resp.Header.Get(unavailableHeader) != "" {
				return errWriterUnavailable
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			if r.Context().Err() != nil {
				return
			}
			// Once the request may have reached the writer, a failure without a
			// response says nothing about whether the write committed. Replaying
			// it could apply it twice, so only requests that are safe to repeat
			// are retried, and the rest get an honest unknown outcome. A 503 the
			// writer marked unavailable, and a failed dial, prove it was not applied.
			if sent.Load() && !errors.Is(err, errWriterUnavailable) && !isDialError(err) && !replaySafe(r) {
				writeOutcomeUnknown(w)
				return
			}
			cause := context.Cause(ctx)
			if errors.Is(cause, errHoldExpired) {
				writeStarting(w)
				return
			}
			if replayable && (cause != nil || errors.Is(err, errWriterUnavailable) || isDialError(err) || isBrokenConn(err)) {
				retry = true
				return
			}
			writeStarting(w)
		},
	}
	out := r.Clone(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		WroteHeaders: func() { sent.Store(true) },
	}))
	if replayable {
		out.Body = http.NoBody
		if body != nil {
			out.Body = io.NopCloser(bytes.NewReader(body))
		}
	}
	proxy.ServeHTTP(w, out)
	return !retry
}
