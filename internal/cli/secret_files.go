package cli

import (
	"bytes"
	"io"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/validation"
)

const (
	maxSecretFile = 1 << 20
	appKeyEnv     = "METRONOME_GITHUB_APP_PRIVATE_KEY"
	serveDBEnv    = "METRONOME_DB"
)

var secretFileName = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)

func knownServeCredential(name string) bool {
	switch name {
	case "GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN", serveDBEnv, appKeyEnv, boardSessionKeyEnv:
		return true
	}
	return false
}

func resolveSecretFiles(names []string) (map[string]string, error) {
	return resolveSecretFilesFromEnv(names, os.LookupEnv)
}

func resolveSecretFilesFromEnv(names []string, lookup func(string) (string, bool)) (map[string]string, error) {
	return resolveSecretFilesWith(names, lookup, func(name string) (string, error) {
		path, _ := lookup(name + "_FILE")
		return readSecretFile(name, path)
	})
}

func resolveSecretFilesWith(names []string, lookup func(string) (string, bool), load func(string) (string, error)) (map[string]string, error) {
	issues := &validation.Issues{}
	values := collectSecretFiles(names, lookup, load, issues)
	if err := issues.First(); err != nil {
		return nil, err
	}
	return values, nil
}

func collectSecretFiles(names []string, lookup func(string) (string, bool), load func(string) (string, error), issues *validation.Issues) map[string]string {
	values := make(map[string]string, len(names))
	seen := make(map[string]bool, len(names))
	for index, name := range names {
		field := validation.Path("--secret-file", index)
		if !secretFileName.MatchString(name) || strings.HasSuffix(name, "_FILE") ||
			(instance.ReservedProcessEnv(name) && !knownServeCredential(name)) {
			if issues.Add(field, usagef("invalid --secret-file name %q", name), "invalid environment variable name") {
				return nil
			}
			continue
		}
		if seen[name] {
			if issues.Add(field, usagef("--secret-file %s declared twice", name), "duplicate mount declaration") {
				return nil
			}
			continue
		}
		seen[name] = true
		if _, exists := lookup(name); exists {
			if issues.Add(field, usagef("%s is also set directly", name), "credential is also set directly") {
				return nil
			}
			continue
		}
		value, err := load(name)
		if err != nil {
			if issues.Add(field, err) {
				return nil
			}
			continue
		}
		if issues.All && strings.TrimSpace(value) == "" {
			issues.Add(field, usagef("%s_FILE is blank", name))
		}
		values[name] = value
	}
	return values
}

func readSecretFile(name, path string) (string, error) {
	if path == "" {
		return "", usagef("%s_FILE is unset or empty", name)
	}
	file, err := os.Open(path)
	if err != nil {
		return "", usagef("%s_FILE cannot be read", name)
	}
	data, err := io.ReadAll(io.LimitReader(file, maxSecretFile+1))
	_ = file.Close()
	if err != nil {
		return "", usagef("%s_FILE cannot be read", name)
	}
	if len(data) == 0 || len(data) > maxSecretFile {
		return "", usagef("%s_FILE must contain 1 byte to 1 MiB", name)
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return "", usagef("%s_FILE contains a NUL byte", name)
	}
	return string(data), nil
}

func (a *app) configureSecretFiles(dbEnv string, profiles []instance.Connector, guard bool) error {
	issues := &validation.Issues{}
	a.configureSecretFilesWith(dbEnv, profiles, guard, issues)
	return issues.First()
}

func (a *app) configureSecretFilesWith(dbEnv string, profiles []instance.Connector, guard bool, issues *validation.Issues) {
	connectorNames := map[string]bool{}
	for _, profile := range profiles {
		for _, name := range profile.TokenEnvs {
			connectorNames[name] = true
		}
		if profile.TokenEnv != "" {
			connectorNames[profile.TokenEnv] = true
		}
	}
	a.fileSecretPrivate = connectorNames
	a.checkSecretFilePolicyWith(dbEnv, connectorNames, guard, issues)
}

func (a *app) checkSecretFilePolicy(dbEnv string, connectorNames map[string]bool, guard bool) error {
	issues := &validation.Issues{}
	a.checkSecretFilePolicyWith(dbEnv, connectorNames, guard, issues)
	return issues.First()
}

func (a *app) checkSecretFilePolicyWith(dbEnv string, connectorNames map[string]bool, guard bool, issues *validation.Issues) {
	for _, name := range slices.Sorted(maps.Keys(a.fileSecrets)) {
		if connectorNames[name+"_FILE"] {
			if issues.Add("--secret-file."+name, usagef("%s_FILE cannot also be a connector credential", name)) {
				return
			}
		}
		if (name == dbEnv || name == serveDBEnv) && connectorNames[name] {
			if issues.Add("--secret-file."+name, usagef("%s cannot be both a file-delivered database and connector credential", name)) {
				return
			}
		}
	}
	if dbEnv != "" {
		connectorNames[dbEnv] = true
	}
	if !guard {
		return
	}
	entries := a.originalEnviron()
	if issues.All {
		entries = slices.Clone(entries)
		slices.Sort(entries)
	}
	for _, entry := range entries {
		name, value, _ := strings.Cut(entry, "=")
		if value == "" {
			continue
		}
		base, path := strings.CutSuffix(name, "_FILE")
		if !connectorNames[name] && path && (a.fileSecrets[base] != "" || base == appKeyEnv || base == boardSessionKeyEnv) {
			continue
		}
		if knownServeCredential(name) || connectorNames[name] || secretEnvName.MatchString(name) {
			if issues.Add("--secret-files-only."+name, usagef("--secret-files-only refuses environment variable %s", name)) {
				return
			}
		}
	}
}

func (a *app) secretFileEnv(base []string) []string {
	if len(a.fileSecrets) == 0 {
		return withoutBoardSessionKey(slices.Clone(base))
	}
	env := make([]string, 0, len(base)+len(a.fileSecrets))
	for _, entry := range base {
		name, _, _ := strings.Cut(entry, "=")
		pathBase, path := strings.CutSuffix(name, "_FILE")
		if a.fileSecrets[name] != "" || (path && a.fileSecrets[pathBase] != "") {
			continue
		}
		env = append(env, entry)
	}
	env = withoutBoardSessionKey(env)
	for _, name := range slices.Sorted(maps.Keys(a.fileSecrets)) {
		if name != serveDBEnv && name != appKeyEnv && name != boardSessionKeyEnv && !a.fileSecretPrivate[name] {
			env = append(env, name+"="+a.fileSecrets[name])
		}
	}
	return a.extendChildEnv(env)
}

func (a *app) extendChildEnv(base []string, extra ...string) []string {
	env := append(base, extra...)
	if len(a.fileSecrets) == 0 {
		return env
	}
	seen := make(map[string]bool, len(env))
	slices.Reverse(env)
	env = slices.DeleteFunc(env, func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		duplicate := seen[name]
		seen[name] = true
		return duplicate
	})
	slices.Reverse(env)
	return env
}

func withoutBoardSessionKey(env []string) []string {
	return slices.DeleteFunc(env, func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		return name == boardSessionKeyEnv || name == boardSessionKeyEnv+"_FILE"
	})
}
