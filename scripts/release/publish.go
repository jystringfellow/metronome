package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func (r *release) githubRelease(ctx context.Context, gh string, out, errOut io.Writer) error {
	args := []string{"release", "create", r.version, "--repo", r.repo, "--verify-tag", "--title", r.version, "--generate-notes"}
	if prerelease(r.version) {
		args = append(args, "--prerelease")
	}
	cmd := exec.CommandContext(ctx, gh, append(args, r.assets()...)...)
	cmd.Stdout, cmd.Stderr = out, errOut
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("gh release create %s: %w", r.version, err)
	}
	return nil
}

const (
	formulaPath  = "Formula/metronome.rb"
	manifestPath = "bucket/metronome.json"
)

// publishTap commits the formula and manifest to the tap's default branch. The token reaches git only
// through GIT_CONFIG_* environment variables, never through arguments or output.
func (r *release) publishTap(ctx context.Context, tap, remote, token string, out io.Writer) error {
	if !repoPattern.MatchString(tap) {
		return fmt.Errorf("tap %q is not OWNER/NAME", tap)
	}
	if prerelease(r.version) {
		_, err := fmt.Fprintf(out, "%s is a prerelease; %s is not updated\n", r.version, tap)
		return err
	}
	if remote == "" {
		if token == "" {
			return errors.New("TAP_TOKEN is not set")
		}
		remote = "https://github.com/" + tap + ".git"
	}
	formula, err := r.formula()
	if err != nil {
		return err
	}
	manifest, err := r.scoopManifest()
	if err != nil {
		return err
	}
	work, err := os.MkdirTemp("", "metronome-tap-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	env := tapEnv(token)
	redact := func(err error) error {
		if err != nil && token != "" {
			basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
			return errors.New(strings.NewReplacer(basic, "[REDACTED]", token, "[REDACTED]").Replace(err.Error()))
		}
		return err
	}
	g := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir, cmd.Env = work, env
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil {
			return "", redact(fmt.Errorf("git %s: %v: %s", args[0], err, strings.TrimSpace(stderr.String())))
		}
		return strings.TrimSpace(stdout.String()), nil
	}
	if _, err := g("clone", "--quiet", "--depth", "1", "--", remote, "."); err != nil {
		return err
	}
	branch, err := g("symbolic-ref", "--short", "HEAD")
	if err != nil {
		return err
	}
	for path, content := range map[string]string{formulaPath: formula, manifestPath: manifest} {
		full := filepath.Join(work, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			return err
		}
	}
	if _, err := g("add", "--", formulaPath, manifestPath); err != nil {
		return err
	}
	status, err := g("status", "--porcelain")
	if err != nil {
		return err
	}
	if status == "" {
		_, err := fmt.Fprintf(out, "%s already points at %s\n", tap, r.version)
		return err
	}
	if _, err := g("commit", "--quiet", "-m", "metronome "+r.version); err != nil {
		return err
	}
	if _, err := g("push", "--quiet", "origin", "HEAD:refs/heads/"+branch); err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "updated %s and %s in %s to %s\n", formulaPath, manifestPath, tap, r.version)
	return err
}

func tapEnv(token string) []string {
	env := []string{}
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if name == "TAP_TOKEN" || strings.HasPrefix(name, "GIT_CONFIG_") {
			continue
		}
		env = append(env, entry)
	}
	env = append(env, "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1")
	if os.Getenv("GIT_AUTHOR_NAME") == "" {
		env = append(env, "GIT_AUTHOR_NAME=metronome release", "GIT_COMMITTER_NAME=metronome release")
	}
	if os.Getenv("GIT_AUTHOR_EMAIL") == "" {
		env = append(env, "GIT_AUTHOR_EMAIL=noreply@github.com", "GIT_COMMITTER_EMAIL=noreply@github.com")
	}
	config := [][2]string{{"commit.gpgsign", "false"}}
	if token != "" {
		basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
		config = append(config, [2]string{"http.https://github.com/.extraheader", "AUTHORIZATION: basic " + basic})
	}
	env = append(env, fmt.Sprintf("GIT_CONFIG_COUNT=%d", len(config)))
	for i, entry := range config {
		env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, entry[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, entry[1]))
	}
	return env
}
