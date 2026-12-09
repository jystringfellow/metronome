package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

const checksumsFile = "checksums.txt"

type target struct{ goos, goarch string }

var targets = []target{
	{"darwin", "amd64"},
	{"darwin", "arm64"},
	{"linux", "amd64"},
	{"linux", "arm64"},
	{"windows", "amd64"},
}

var versionPattern = regexp.MustCompile(`\Av(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?\z`)

var repoPattern = regexp.MustCompile(`\A[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+\z`)

func checkVersion(version string) error {
	if !versionPattern.MatchString(version) {
		return fmt.Errorf("version %q is not a release tag like v1.2.3 or v1.2.3-rc.1", version)
	}
	return nil
}

func prerelease(version string) bool { return strings.Contains(version, "-") }

func (t target) archive(version string) string {
	ext := ".tar.gz"
	if t.goos == "windows" {
		ext = ".zip"
	}
	return fmt.Sprintf("metronome_%s_%s_%s%s", strings.TrimPrefix(version, "v"), t.goos, t.goarch, ext)
}

func (t target) binary() string {
	if t.goos == "windows" {
		return "metronome.exe"
	}
	return "metronome"
}

func fileSHA256(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

var checksumLine = regexp.MustCompile(`\A([0-9a-f]{64})  ([A-Za-z0-9_.-]+)\z`)

// parseChecksums reads sha256sum output, refusing anything it cannot account for.
func parseChecksums(data []byte) (map[string]string, error) {
	sums := map[string]string{}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for line := 1; scanner.Scan(); line++ {
		match := checksumLine.FindStringSubmatch(scanner.Text())
		if match == nil {
			return nil, fmt.Errorf("%s line %d is not a SHA-256 checksum line", checksumsFile, line)
		}
		if _, dup := sums[match[2]]; dup {
			return nil, fmt.Errorf("%s lists %s twice", checksumsFile, match[2])
		}
		sums[match[2]] = match[1]
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if len(sums) == 0 {
		return nil, fmt.Errorf("%s is empty", checksumsFile)
	}
	return sums, nil
}

func formatChecksums(sums map[string]string) []byte {
	var buf bytes.Buffer
	names := make([]string, 0, len(sums))
	for name := range sums {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		fmt.Fprintf(&buf, "%s  %s\n", sums[name], name)
	}
	return buf.Bytes()
}

// verifyRelease checks that dir holds exactly one archive per target, each listed in checksums.txt with a
// matching SHA-256, and returns the listed checksums.
func verifyRelease(dir string) (map[string]string, error) {
	data, err := os.ReadFile(filepath.Join(dir, checksumsFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%s is missing from %s", checksumsFile, dir)
	}
	if err != nil {
		return nil, err
	}
	sums, err := parseChecksums(data)
	if err != nil {
		return nil, err
	}
	archives := map[string]bool{}
	for name := range sums {
		archives[name] = false
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == checksumsFile {
			continue
		}
		want, listed := sums[name]
		if !listed {
			return nil, fmt.Errorf("missing checksum for %s", name)
		}
		got, err := fileSHA256(filepath.Join(dir, name))
		if err != nil {
			return nil, err
		}
		if got != want {
			return nil, fmt.Errorf("checksum mismatch for %s: %s lists %s, file is %s", name, checksumsFile, want, got)
		}
		archives[name] = true
	}
	for name, present := range archives {
		if !present {
			return nil, fmt.Errorf("%s lists %s, which is not in %s", checksumsFile, name, dir)
		}
	}
	return sums, nil
}

type release struct {
	version, repo string
	dir           string
	sums          map[string]string
}

// loadRelease verifies dir and checks it holds an archive for every target of version.
func loadRelease(version, repo, dir string) (*release, error) {
	if err := checkVersion(version); err != nil {
		return nil, err
	}
	if !repoPattern.MatchString(repo) {
		return nil, fmt.Errorf("repository %q is not OWNER/NAME", repo)
	}
	sums, err := verifyRelease(dir)
	if err != nil {
		return nil, err
	}
	if err := requireTargets(version, sums); err != nil {
		return nil, err
	}
	return &release{version: version, repo: repo, dir: dir, sums: sums}, nil
}

func requireTargets(version string, sums map[string]string) error {
	for _, t := range targets {
		if _, ok := sums[t.archive(version)]; !ok {
			return fmt.Errorf("missing checksum for %s", t.archive(version))
		}
	}
	return nil
}

func (r *release) url(t target) string {
	return fmt.Sprintf("https://github.com/%s/releases/download/%s/%s", r.repo, r.version, t.archive(r.version))
}

func (r *release) sha(t target) string { return r.sums[t.archive(r.version)] }

func (r *release) assets() []string {
	paths := []string{}
	for _, t := range targets {
		paths = append(paths, filepath.Join(r.dir, t.archive(r.version)))
	}
	return append(paths, filepath.Join(r.dir, checksumsFile))
}
