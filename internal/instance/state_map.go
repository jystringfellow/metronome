package instance

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jystringfellow/metronome/internal/ado"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/validation"
)

type StateMap struct {
	Flat   map[string]string
	ByType map[string]map[string]string
}

func (m StateMap) IsZero() bool { return m.Flat == nil && m.ByType == nil }

func (m StateMap) MarshalJSON() ([]byte, error) {
	entries := map[string]any{}
	for key, value := range m.Flat {
		entries[key] = value
	}
	for key, value := range m.ByType {
		entries[key] = value
	}
	return json.Marshal(entries)
}

func readObject(data []byte, visit func(string, json.RawMessage) error) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return fmt.Errorf("expected JSON object")
	}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return err
		}
		if err := visit(token.(string), value); err != nil {
			return err
		}
	}
	_, err := decoder.Token()
	return err
}

func (m *StateMap) UnmarshalJSON(data []byte) error {
	decoded := StateMap{ByType: map[string]map[string]string{}}
	seen := map[string]bool{}
	readState := func(data json.RawMessage) (string, error) {
		var value *string
		if err := json.Unmarshal(data, &value); err != nil || value == nil {
			return "", fmt.Errorf("expected State string")
		}
		return *value, nil
	}
	err := readObject(data, func(key string, data json.RawMessage) error {
		if seen[key] {
			return fmt.Errorf("duplicate key")
		}
		seen[key] = true
		if bytes.HasPrefix(bytes.TrimSpace(data), []byte("{")) {
			mapping := map[string]string{}
			if err := readObject(data, func(key string, data json.RawMessage) error {
				if _, exists := mapping[key]; exists {
					return fmt.Errorf("duplicate transition")
				}
				state, err := readState(data)
				mapping[key] = state
				return err
			}); err != nil {
				return err
			}
			decoded.ByType[key] = mapping
			return nil
		}
		state, err := readState(data)
		if decoded.Flat == nil {
			decoded.Flat = map[string]string{}
		}
		decoded.Flat[key] = state
		return err
	})
	if err != nil {
		return fmt.Errorf("invalid state_map: %w", err)
	}
	if len(decoded.ByType) == 0 {
		decoded.ByType = nil
		if decoded.Flat == nil {
			decoded.Flat = map[string]string{}
		}
	}
	*m = decoded
	return nil
}

func (p *LoopRegistry) checkStateMap(m StateMap, issues *validation.Issues) {
	check := func(mapping map[string]string, path string) {
		for _, transition := range slices.Sorted(maps.Keys(mapping)) {
			state := mapping[transition]
			if !github.KnownTransition(transition) || state == "" || strings.TrimSpace(state) != state || !p.connectorValue(state) {
				if issues.Add(validation.Path(path, transition), fmt.Errorf("invalid state_map transition or State")) {
					return
				}
			}
		}
	}
	check(m.Flat, "")
	if issues.Stopped() {
		return
	}
	var seen []string
	for _, name := range slices.Sorted(maps.Keys(m.ByType)) {
		mapping := m.ByType[name]
		if !ado.ValidStateMapType(name) || !p.connectorValue(name) || mapping == nil {
			if issues.Add(name, fmt.Errorf("invalid state_map work item type or map")) {
				return
			}
		}
		for _, previous := range seen {
			if strings.EqualFold(previous, name) {
				if issues.Add(name, fmt.Errorf("duplicate state_map work item type")) {
					return
				}
				break
			}
		}
		seen = append(seen, name)
		check(mapping, name)
		if issues.Stopped() {
			return
		}
	}
}
