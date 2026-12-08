package instance

import (
	"bytes"
	"encoding/json"
	"github.com/jystringfellow/metronome/internal/githubapp"
)

// GitHubToken declares a dispatch command's opt-in read-only grant.
type GitHubToken struct {
	Permissions map[string]string `json:"permissions"`
}

func (token *GitHubToken) UnmarshalJSON(data []byte) error {
	if err := rejectDuplicateKeys(data); err != nil {
		return err
	}
	var wire struct {
		Permissions json.RawMessage `json:"permissions"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&wire); err != nil {
		return err
	}
	if err := rejectDuplicateKeys(wire.Permissions); err != nil {
		return err
	}
	if err := json.Unmarshal(wire.Permissions, &token.Permissions); err != nil {
		return err
	}
	return githubapp.DispatchPermissions(token.Permissions)
}
