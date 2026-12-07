package notion

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/jystringfellow/metronome/internal/flow"
)

const maxEntries = 1000
const maxRing = 20

type entry struct {
	Adopted int64  `json:"a,omitempty"`
	Seq     int64  `json:"q"`
	Status  string `json:"s,omitempty"`
	Base    string `json:"b,omitempty"`
	Target  string `json:"t,omitempty"`
}

type acknowledgement struct {
	Seq  int64  `json:"q"`
	Page string `json:"p"`
	Kind string `json:"k"`
}

type publishState struct {
	Version int               `json:"v"`
	Source  string            `json:"ds"`
	Seq     int64             `json:"seq"`
	Done    int               `json:"done"`
	Pages   map[string]entry  `json:"p,omitempty"`
	Ring    []acknowledgement `json:"r,omitempty"`
}

func compactID(id string) string { return strings.ReplaceAll(id, "-", "") }

func optionHash(id string) string {
	hash := sha256.Sum256([]byte(id))
	return hex.EncodeToString(hash[:6])
}

var hashPattern = regexp.MustCompile(`^[0-9a-f]{12}$`)

func validBaseline(value string) bool {
	return value == "" || value == "none" || hashPattern.MatchString(value)
}

func loadState(path, source string) (publishState, error) {
	state := publishState{Pages: map[string]entry{}}
	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return state, err
		}
		if len(data) > flow.MaxPublisherState || json.Unmarshal(data, &state) != nil {
			return state, fmt.Errorf("invalid Notion publisher state")
		}
	}
	if state.Version == 0 && state.Source == "" && state.Seq == 0 && state.Done == 0 && len(state.Pages) == 0 && len(state.Ring) == 0 {
		state.Version, state.Source = 1, compactID(source)
	}
	if state.Version != 1 || state.Source != compactID(source) || state.Seq < 0 || state.Done < 0 || len(state.Pages) > maxEntries || len(state.Ring) > maxRing {
		return state, fmt.Errorf("invalid Notion publisher state or different data source; use a separate publisher name per source")
	}
	if state.Pages == nil {
		state.Pages = map[string]entry{}
	}
	pending := 0
	for key, page := range state.Pages {
		if !validKey(key) || page.Seq < 0 || page.Adopted < 0 || !validBaseline(page.Status) || !validBaseline(page.Base) ||
			(page.Target == "" && page.Base != "") || (page.Target != "" && !hashPattern.MatchString(page.Target)) {
			return state, fmt.Errorf("invalid Notion publisher page state")
		}
		if page.Target != "" {
			pending++
		}
	}
	if pending > 1 {
		return state, fmt.Errorf("Notion publisher state has multiple pending writes")
	}
	for _, record := range state.Ring {
		if !validKey(record.Page) || record.Seq < 0 || (record.Kind != "skip" && record.Kind != "foreign") {
			return state, fmt.Errorf("invalid Notion publisher acknowledgement")
		}
	}
	return state, nil
}

func validKey(key string) bool {
	id, ok := ID(key)
	return ok && key == compactID(id)
}

func (s *publishState) save(path string) error {
	if path == "" {
		return nil
	}
	data, err := json.Marshal(s)
	if err != nil || len(data) > flow.MaxPublisherState {
		return fmt.Errorf("invalid or oversized Notion publisher state")
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".notion-publish-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(data)
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(file.Name(), path)
}

func (s *publishState) put(key string, value entry) {
	s.Pages[key] = value
	if len(s.Pages) <= maxEntries {
		return
	}
	var oldest string
	for key, page := range s.Pages {
		if page.Target == "" && (oldest == "" || page.Seq < s.Pages[oldest].Seq || (page.Seq == s.Pages[oldest].Seq && key < oldest)) {
			oldest = key
		}
	}
	delete(s.Pages, oldest)
}

func (s *publishState) acknowledge(seq int64, id, kind string) {
	key := compactID(id)
	if record := s.Pages[key]; record.Target != "" {
		s.put(key, entry{Seq: seq, Status: record.Target, Adopted: record.Adopted})
	}
	if len(s.Ring) == maxRing {
		copy(s.Ring, s.Ring[1:])
		s.Ring = s.Ring[:maxRing-1]
	}
	s.Ring = append(s.Ring, acknowledgement{seq, key, kind})
}
