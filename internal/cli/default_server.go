package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
)

type savedDefaults struct {
	Server string `json:"server"`
}

func defaultsPath(configDir func() (string, error)) (string, error) {
	dir, err := configDir()
	if err != nil {
		return "", fmt.Errorf("locate config directory: %w", err)
	}
	return filepath.Join(dir, "metronome", "defaults.json"), nil
}

func validDefaultServer(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" && u.User == nil
}

// readDefaultServer returns "" when no default server has been saved.
func readDefaultServer(configDir func() (string, error)) (string, error) {
	path, err := defaultsPath(configDir)
	if err != nil {
		return "", err
	}
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer file.Close()
	const max = 16 << 10
	data, err := io.ReadAll(io.LimitReader(file, max+1))
	if err != nil {
		return "", err
	}
	var saved savedDefaults
	if len(data) > max || json.Unmarshal(data, &saved) != nil || (saved.Server != "" && !validDefaultServer(saved.Server)) {
		return "", fmt.Errorf("invalid saved defaults in %s; run metronome login --server URL again", path)
	}
	return saved.Server, nil
}

func writeDefaultServer(configDir func() (string, error), server string) error {
	path, err := defaultsPath(configDir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".defaults-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	err = json.NewEncoder(file).Encode(savedDefaults{Server: server})
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}
