package api

import (
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/jystringfellow/metronome/internal/flow"
)

type boardQueryKey struct {
	archived                 bool
	workstream, group, label string
}

type boardVersion struct {
	seq                 int64
	health, reviewReads uint64
}

func (v boardVersion) dominates(other boardVersion) bool {
	return v.seq >= other.seq && v.health >= other.health && v.reviewReads >= other.reviewReads
}

type boardEntry struct {
	version                    boardVersion
	tip                        string
	identity, compressed       []byte
	identityDigest, gzipDigest [32]byte
	gzipOnce                   sync.Once
	gzipErr                    error
}

func encodeBoard(version boardVersion, tip string, board Board) (*boardEntry, error) {
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(board); err != nil {
		return nil, err
	}
	return &boardEntry{version: version, tip: tip, identity: buf.Bytes(), identityDigest: sha256.Sum256(buf.Bytes())}, nil
}

type boardFlight struct {
	done  chan struct{}
	entry *boardEntry
	err   error
}

type boardCache struct {
	builds         atomic.Uint64
	serializations atomic.Uint64
	mu             sync.Mutex
	incarnation    [16]byte
	version        boardVersion
	entries        map[boardQueryKey]*boardFlight
	completed      []boardQueryKey
}

func newBoardCache() *boardCache {
	cache := &boardCache{entries: make(map[boardQueryKey]*boardFlight)}
	if _, err := rand.Read(cache.incarnation[:]); err != nil {
		panic(err)
	}
	return cache
}

const boardCacheLimit = 64

var errBoardResample = errors.New("board version advanced")

func (c *boardCache) get(query boardQueryKey, version boardVersion, build func() (*boardEntry, error)) (*boardEntry, error) {
	c.mu.Lock()
	if version != c.version {
		if !version.dominates(c.version) {
			c.mu.Unlock()
			return nil, errBoardResample
		}
		c.version = version
		c.entries = make(map[boardQueryKey]*boardFlight)
		c.completed = nil
	}
	if flight := c.entries[query]; flight != nil {
		c.mu.Unlock()
		<-flight.done
		return flight.entry, flight.err
	}
	if len(c.entries) >= boardCacheLimit {
		if len(c.completed) == 0 {
			c.mu.Unlock()
			return build()
		}
		delete(c.entries, c.completed[0])
		c.completed = c.completed[1:]
	}
	flight := &boardFlight{done: make(chan struct{})}
	c.entries[query] = flight
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if flight.entry == nil && flight.err == nil {
			flight.err = errors.New("board build did not complete")
		}
		if c.entries[query] == flight {
			if flight.err != nil || flight.entry.version != version {
				delete(c.entries, query)
			} else {
				c.completed = append(c.completed, query)
			}
		}
		close(flight.done)
	}()
	flight.entry, flight.err = build()
	return flight.entry, flight.err
}

func (s *server) boardVersion(query boardQueryKey) (boardVersion, bool) {
	var version boardVersion
	var found bool
	s.eng.ViewSeq(func(seq int64, _ string, st *flow.State) {
		version.seq = seq
		version.reviewReads = s.reviewReads.version()
		found = query.workstream == "" || st.Workstreams[query.workstream] != nil
	})
	if s.health != nil {
		version.health = s.health.Version()
	}
	return version, found
}

func acceptsGzip(header string) bool {
	var wildcard, gzip, explicit bool
	for _, value := range strings.Split(header, ",") {
		parts := strings.Split(value, ";")
		coding := strings.TrimSpace(parts[0])
		quality := 1.0
		for _, param := range parts[1:] {
			name, val, ok := strings.Cut(strings.TrimSpace(param), "=")
			if ok && strings.EqualFold(strings.TrimSpace(name), "q") {
				parsed, err := strconv.ParseFloat(strings.TrimSpace(val), 64)
				if err != nil || parsed < 0 || parsed > 1 {
					quality = 0
				} else {
					quality = parsed
				}
			}
		}
		if strings.EqualFold(coding, "gzip") {
			explicit = true
			gzip = gzip || quality > 0
		}
		if coding == "*" {
			wildcard = wildcard || quality > 0
		}
	}
	return gzip || !explicit && wildcard
}

func matchesBoardETag(header, tag string) bool {
	header = strings.TrimSpace(header)
	if header == "*" {
		return true
	}
	matched := false
	for header != "" {
		header = strings.TrimSpace(header)
		if strings.HasPrefix(header, ",") {
			header = header[1:]
			continue
		}
		header = strings.TrimPrefix(header, "W/")
		if !strings.HasPrefix(header, `"`) {
			return false
		}
		end := strings.IndexByte(header[1:], '"') + 1
		if end == 0 {
			return false
		}
		matched = matched || header[:end+1] == tag
		header = strings.TrimSpace(header[end+1:])
		if header != "" && !strings.HasPrefix(header, ",") {
			return false
		}
	}
	return matched
}

func (s *server) serveBoard(w http.ResponseWriter, r *http.Request, query boardQueryKey, entry *boardEntry) {
	encoding := "identity"
	payload, digest := entry.identity, entry.identityDigest
	if acceptsGzip(strings.Join(r.Header.Values("Accept-Encoding"), ",")) {
		entry.gzipOnce.Do(func() {
			var buf bytes.Buffer
			writer := gzip.NewWriter(&buf)
			_, entry.gzipErr = writer.Write(entry.identity)
			entry.gzipErr = errors.Join(entry.gzipErr, writer.Close())
			entry.compressed = buf.Bytes()
			entry.gzipDigest = sha256.Sum256(entry.compressed)
		})
		if entry.gzipErr != nil {
			writeError(w, entry.gzipErr)
			return
		}
		encoding = "gzip"
		payload, digest = entry.compressed, entry.gzipDigest
	}
	reader := "anonymous"
	if auth := flow.VerifiedAuth(r.Context()); auth != nil {
		reader = fmt.Sprintf("%q %q %q", auth.Issuer, auth.Subject, r.Header.Get(HeaderActor))
	}
	// Board payloads are reader-invariant for a query, but validators are reader-scoped.
	tag := fmt.Sprintf(`"%x"`, sha256.Sum256(fmt.Appendf(nil, "%x %d %d %d %q %t %q %q %q %q %q %x", s.boardCache.incarnation, entry.version.seq, entry.version.health, entry.version.reviewReads, entry.tip, query.archived, query.workstream, query.group, query.label, encoding, reader, digest)))
	var vary []string
	seen := make(map[string]bool)
	addVary := func(value string) {
		for _, token := range strings.Split(value, ",") {
			token = strings.TrimSpace(token)
			key := strings.ToLower(token)
			if token != "" && !seen[key] {
				vary = append(vary, token)
				seen[key] = true
			}
		}
	}
	for _, value := range w.Header().Values("Vary") {
		addVary(value)
	}
	addVary("Accept-Encoding")
	if s.boardSessions {
		addVary("Cookie")
	}
	if s.authEnabled {
		addVary("Authorization")
		w.Header().Set("Cache-Control", "no-store")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}
	w.Header().Set("Vary", strings.Join(vary, ", "))
	w.Header().Set("ETag", tag)
	if matchesBoardETag(strings.Join(r.Header.Values("If-None-Match"), ","), tag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if encoding == "gzip" {
		w.Header().Set("Content-Encoding", encoding)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(payload)
	}
}
