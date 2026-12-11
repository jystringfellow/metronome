package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jystringfellow/metronome/internal/brand"
	"github.com/jystringfellow/metronome/internal/buildinfo"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/oidc"
	"github.com/jystringfellow/metronome/internal/supervise"
)

type Pinger interface {
	Ping(context.Context) error
}

type Service struct {
	auth            AuthOptions
	ready           atomic.Pointer[readyService]
	health          atomic.Pointer[supervise.Health]
	teamNotifyScope atomic.Pointer[teamNotifyScope]
	brand           atomic.Pointer[brand.Assets]
	reviews         atomic.Pointer[ReviewReader]
	sources         atomic.Pointer[SourceReader]
	skills          atomic.Pointer[SkillAdmin]
	canceller       atomic.Pointer[DispatcherCanceller]
	cancelWait      atomic.Int64
	reviewReads     *reviewReadStore
	boardSessions
	admission sync.Mutex
	state     string
	hold      time.Duration
	wake      chan struct{}
	inflight  sync.WaitGroup

	writerMu      sync.Mutex
	writer        string
	writerChanged chan struct{}
	forwardOnce   sync.Once
	forwardRT     *http.Transport
	heldOnce      sync.Once
	heldLimit     int
	bodyTimeout   time.Duration
	heldBodies    chan struct{}
}

type teamNotifyScope struct {
	since       time.Time
	workstreams []string
}

func (s *Service) TeamNotifyScope(since time.Time, workstreams []string) {
	s.teamNotifyScope.Store(&teamNotifyScope{since: since, workstreams: slices.Clone(workstreams)})
}

type readyService struct {
	starting bool
	eng      *flow.Engine
	store    Pinger
	handler  http.Handler
}

func NewService(options ...AuthOptions) *Service {
	s := &Service{reviewReads: newReviewReadStore()}
	if len(options) != 0 {
		s.auth = options[0]
		s.auth.Config.InstanceID = ""
		if s.auth.Authenticator != nil {
			var id [16]byte
			rand.Read(id[:])
			s.auth.Config.InstanceID = hex.EncodeToString(id[:])
		}
		cfg := &s.auth.Config
		if cfg.ClientID != "" {
			if cfg.CLISignIn == "" {
				cfg.CLISignIn = "device"
				if cfg.CLICodeClientID != "" {
					cfg.CLISignIn = "code"
				}
			}
			if cfg.CLISignIn == "code" && cfg.CLICodeClientID == "" {
				cfg.CLICodeClientID = cfg.ClientID
			}
		} else {
			cfg.CLISignIn, cfg.CLICodeClientID = "", ""
		}
		if param, err := oidc.ResolveIDPHintParam(cfg.Issuer, cfg.IDPHint, cfg.IDPHintParam); err == nil {
			cfg.IDPHintParam = param
		} else {
			cfg.IDPHint, cfg.IDPHintParam = "", ""
		}

		s.auth.Config.BrowserSessions = s.auth.Authenticator != nil && s.auth.BoardOrigin != ""
		s.auth.Config.BoardSignIn, s.auth.Config.BoardAutoSignIn = "", false
		if !s.auth.Config.BrowserSessions || s.auth.BoardClientID == "" {
			s.auth.BoardAutoSignIn = false
		}
		if s.auth.Config.BrowserSessions {
			s.auth.Config.BoardSignIn = "device"
			if s.auth.BoardClientID != "" {
				s.auth.Config.BoardSignIn = "redirect"
				s.auth.Config.BoardAutoSignIn = s.auth.BoardAutoSignIn
			}
		}
		if s.auth.BoardSignInTimeout <= 0 {
			s.auth.BoardSignInTimeout = 15 * time.Minute
		}
	}
	if s.auth.BoardSignIn == "" || s.auth.BoardSignIn == "anyone" {
		s.auth.BoardSignIn = "anyone"
	} else {
		s.auth.BoardSignIn = "roles"
	}
	return s
}

func (s *Service) Ready(eng *flow.Engine, store Pinger) {
	s.admission.Lock()
	defer s.admission.Unlock()
	if s.state == "fenced" || s.state == "stopped" || s.state == "draining" {
		return
	}
	s.ready.Store(&readyService{eng: eng, store: store, handler: handler(eng, s.health.Load(), s.brand.Load(), s.reviewReader(), s.reviewReads, s.sourceReader(), s)})
	s.state = "ready"
	if s.wake != nil {
		close(s.wake)
		s.wake = nil
	}
}

func (s *Service) StartStandby(hold time.Duration) {
	s.admission.Lock()
	defer s.admission.Unlock()
	s.hold, s.state, s.wake = hold, "starting", make(chan struct{})
}

func (s *Service) SetStatus(status string) {
	s.admission.Lock()
	defer s.admission.Unlock()
	if s.state == "fenced" || (s.state == "stopped" && status != "fenced") {
		return
	}
	s.state = status
	if s.wake != nil && (status == "ready" || status == "stopped" || status == "fenced" || status == "draining") {
		close(s.wake)
		s.wake = nil
	}
}

func (s *Service) becameWriter() bool {
	s.admission.Lock()
	defer s.admission.Unlock()
	return s.state == "ready"
}

func (s *Service) WaitHandlers() { s.inflight.Wait() }

func (s *Service) Bootstrap(eng *flow.Engine, store Pinger) {
	s.ready.Store(&readyService{starting: true, eng: eng, store: store, handler: handler(eng, s.health.Load(), s.brand.Load(), s.reviewReader(), s.reviewReads, nil, s)})
}

func (s *Service) Sources(reader SourceReader) {
	s.sources.Store(&reader)
}

func (s *Service) sourceReader() SourceReader {
	if reader := s.sources.Load(); reader != nil {
		return *reader
	}
	return nil
}

func (s *Service) DispatcherCanceller(canceller DispatcherCanceller) {
	s.canceller.Store(&canceller)
}

func (s *Service) SetDispatcherCancelWait(wait time.Duration) {
	s.cancelWait.Store(int64(wait))
}

func (s *Service) dispatcherCanceller() (DispatcherCanceller, time.Duration) {
	wait := DefaultDispatcherCancelWait
	if configured := time.Duration(s.cancelWait.Load()); configured > 0 {
		wait = configured
	}
	if canceller := s.canceller.Load(); canceller != nil {
		return *canceller, wait
	}
	return nil, wait
}

func (s *Service) Reviews(reader ReviewReader) {
	s.reviews.Store(&reader)
}

func (s *Service) reviewReader() ReviewReader {
	if reader := s.reviews.Load(); reader != nil {
		return *reader
	}
	return nil
}

func (s *Service) Brand(assets *brand.Assets) {
	s.brand.Store(assets)
}

func (s *Service) Health(h *supervise.Health) {
	s.health.Store(h)
}

func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	probe := (r.Method == http.MethodGet || r.Method == http.MethodHead) && (r.URL.Path == "/readyz" || r.URL.Path == "/healthz")
	s.admission.Lock()
	state, wake, hold := s.state, s.wake, s.hold
	if probe && r.URL.Path == "/readyz" && state != "" && state != "ready" {
		s.admission.Unlock()
		code := http.StatusServiceUnavailable
		if state == "standby" || state == "taking_over" {
			code = http.StatusOK
		}
		w.Header().Set("Cache-Control", "no-store")
		body := map[string]string{"status": state}
		if writer, _ := s.writerSnapshot(); writer != "" && state == "standby" {
			body["writer"] = writer
		}
		writeJSON(w, code, body)
		return
	}
	if !probe && r.Context().Value(localRequest{}) != true && wake != nil {
		s.admission.Unlock()
		if !s.holdOrForward(w, r, hold, wake) {
			return
		}
		s.admission.Lock()
		state = s.state
	}
	if !probe && (state == "stopped" || state == "fenced") {
		s.admission.Unlock()
		writeStarting(w)
		return
	}
	if !probe {
		s.inflight.Add(1)
		defer s.inflight.Done()
	}
	s.admission.Unlock()
	if rejectReservedRequestID(w, r) {
		return
	}
	ready := s.ready.Load()
	var eng *flow.Engine
	bootstrapping := false
	if ready != nil {
		if ready.starting && r.Context().Value(localRequest{}) != true {
			ready = nil
			bootstrapping = true
		} else {
			eng = ready.eng
		}
	}
	if bootstrapping && s.redirectMode() && isCallback(r) {
		w.Header().Set("Retry-After", "1")
		writeCallbackPage(w, http.StatusServiceUnavailable, callbackStarting, "/")
		return
	}
	if !bootstrapping {
		r = s.authenticate(w, r, eng)
		if r == nil {
			return
		}
	}
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		switch r.URL.Path {
		case "/healthz":
			w.Header().Set("Cache-Control", "no-store")
			var slackAsks *supervise.SlackAskStatus
			if health := s.health.Load(); health != nil {
				for _, loop := range health.Snapshot().Loops {
					if loop.Kind == "slack" && loop.SlackAsks != nil {
						slackAsks = loop.SlackAsks
						break
					}
				}
			}
			writeJSON(w, http.StatusOK, struct {
				Status    string                    `json:"status"`
				SlackAsks *supervise.SlackAskStatus `json:"slack_asks,omitempty"`
				buildinfo.Info
			}{Status: "ok", SlackAsks: slackAsks, Info: buildinfo.Get()})
			return
		case "/readyz":
			w.Header().Set("Cache-Control", "no-store")
			if ready == nil || ready.starting {
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "starting"})
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
			defer cancel()
			if err := ready.store.Ping(ctx); err != nil {
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable", "error": err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"status": "ready", "last_seq": ready.eng.LastSeq()})
			return
		}
	}
	if (r.Method == http.MethodGet || r.Method == http.MethodHead) && r.URL.Path == "/v1/auth/config" {
		if s.auth.Authenticator == nil {
			writeError(w, &flow.Error{Code: flow.CodeNotFound, Message: "authentication is off"})
		} else {
			w.Header().Set("Cache-Control", "no-store")
			writeJSON(w, http.StatusOK, s.auth.Config)
		}
		return
	}
	if ready == nil {
		writeStarting(w)
		return
	}
	ready.handler.ServeHTTP(w, r)
}

func writeStarting(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "1")
	w.Header().Set(unavailableHeader, "starting")
	writeError(w, &flow.Error{Code: "unavailable", Message: "metronome is starting"})
}
