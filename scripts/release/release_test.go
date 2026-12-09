package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"flag"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite the golden files in testdata")

const sampleVersion = "v1.4.2"

func sampleRelease(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	sums := map[string]string{}
	for _, target := range targets {
		name := target.archive(sampleVersion)
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("sample "+name+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		sum, err := fileSHA256(path)
		if err != nil {
			t.Fatal(err)
		}
		sums[name] = sum
	}
	if err := os.WriteFile(filepath.Join(dir, checksumsFile), formatChecksums(sums), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func runRelease(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out, errOut bytes.Buffer
	err := run(t.Context(), args, &out, &errOut, func(string) string { return "" })
	return out.String(), err
}

func golden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Fatalf("%s differs from the generated output:\n%s", path, got)
	}
}

func TestFormulaFromSampleRelease(t *testing.T) {
	dir := sampleRelease(t)
	got, err := runRelease(t, "formula", "-version", sampleVersion, "-dir", dir)
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "metronome.rb", got)
	for _, target := range targets[:4] {
		name := target.archive(sampleVersion)
		sum, _ := fileSHA256(filepath.Join(dir, name))
		want := "url \"https://github.com/playlist-tech/metronome/releases/download/v1.4.2/" + name + "\"\n      sha256 \"" + sum + "\""
		if !strings.Contains(got, want) {
			t.Errorf("formula lacks %s", want)
		}
	}
	if strings.Contains(got, "windows") {
		t.Error("formula refers to the Windows archive")
	}
}

func TestScoopManifestFromSampleRelease(t *testing.T) {
	dir := sampleRelease(t)
	got, err := runRelease(t, "scoop", "-version", sampleVersion, "-dir", dir, "-repo", "acme/example")
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "metronome.json", got)
	var manifest scoopManifest
	if err := json.Unmarshal([]byte(got), &manifest); err != nil {
		t.Fatal(err)
	}
	sum, _ := fileSHA256(filepath.Join(dir, "metronome_1.4.2_windows_amd64.zip"))
	arch := manifest.Architecture["64bit"]
	if manifest.Version != "1.4.2" || manifest.Bin != "metronome.exe" || manifest.Homepage != "https://github.com/acme/example" ||
		arch.URL != "https://github.com/acme/example/releases/download/v1.4.2/metronome_1.4.2_windows_amd64.zip" || arch.Hash != sum || len(manifest.Architecture) != 1 {
		t.Fatalf("manifest: %+v", manifest)
	}
}

func TestRefusesArchivesNotListedExactlyOnceInChecksums(t *testing.T) {
	for _, test := range []struct {
		name   string
		damage func(t *testing.T, dir string)
		want   string
	}{
		{"no checksums file", func(t *testing.T, dir string) {
			remove(t, filepath.Join(dir, checksumsFile))
		}, "checksums.txt is missing"},
		{"archive not listed", func(t *testing.T, dir string) {
			rewriteChecksums(t, dir, func(lines []string) []string { return lines[1:] })
		}, "missing checksum for metronome_1.4.2_darwin_amd64.tar.gz"},
		{"target archive absent", func(t *testing.T, dir string) {
			remove(t, filepath.Join(dir, "metronome_1.4.2_linux_arm64.tar.gz"))
		}, "lists metronome_1.4.2_linux_arm64.tar.gz, which is not in"},
		{"target missing entirely", func(t *testing.T, dir string) {
			remove(t, filepath.Join(dir, "metronome_1.4.2_windows_amd64.zip"))
			rewriteChecksums(t, dir, func(lines []string) []string {
				return slices.DeleteFunc(lines, func(line string) bool { return strings.Contains(line, "windows") })
			})
		}, "missing checksum for metronome_1.4.2_windows_amd64.zip"},
		{"empty checksums", func(t *testing.T, dir string) {
			rewriteChecksums(t, dir, func([]string) []string { return nil })
		}, "checksums.txt is empty"},
		{"malformed line", func(t *testing.T, dir string) {
			rewriteChecksums(t, dir, func(lines []string) []string { return append(lines, "not-a-checksum  extra") })
		}, "is not a SHA-256 checksum line"},
		{"duplicate line", func(t *testing.T, dir string) {
			rewriteChecksums(t, dir, func(lines []string) []string { return append(lines, lines[0]) })
		}, "twice"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := sampleRelease(t)
			test.damage(t, dir)
			assertRefused(t, dir, test.want)
		})
	}
}

func TestRefusesMismatchedChecksum(t *testing.T) {
	dir := sampleRelease(t)
	if err := os.WriteFile(filepath.Join(dir, "metronome_1.4.2_darwin_arm64.tar.gz"), []byte("tampered\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	assertRefused(t, dir, "checksum mismatch for metronome_1.4.2_darwin_arm64.tar.gz")

	dir = sampleRelease(t)
	rewriteChecksums(t, dir, func(lines []string) []string {
		lines[0] = strings.Repeat("0", 64) + lines[0][64:]
		return lines
	})
	assertRefused(t, dir, "checksum mismatch for metronome_1.4.2_darwin_amd64.tar.gz")
}

func assertRefused(t *testing.T, dir, want string) {
	t.Helper()
	commands := [][]string{
		{"verify", "-version", sampleVersion, "-dir", dir},
		{"formula", "-version", sampleVersion, "-dir", dir},
		{"scoop", "-version", sampleVersion, "-dir", dir},
		{"github-release", "-version", sampleVersion, "-dir", dir, "-gh", "/nonexistent/gh"},
		{"publish", "-version", sampleVersion, "-dir", dir, "-tap", "acme/homebrew-example", "-remote", "/nonexistent"},
	}
	for _, args := range commands {
		out, err := runRelease(t, args...)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want an error containing %q", args[0], err, want)
		}
		if out != "" {
			t.Errorf("%s printed output for a refused release: %q", args[0], out)
		}
	}
}

func remove(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
}

func rewriteChecksums(t *testing.T, dir string, edit func([]string) []string) {
	t.Helper()
	path := filepath.Join(dir, checksumsFile)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := edit(strings.Split(strings.TrimSuffix(string(data), "\n"), "\n"))
	text := strings.Join(lines, "\n")
	if text != "" {
		text += "\n"
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRefusesBadVersionAndRepo(t *testing.T) {
	dir := sampleRelease(t)
	for _, version := range []string{"1.4.2", "v1.4", "v01.4.2", "v1.4.2+meta", "v1.4.2\n"} {
		if _, err := runRelease(t, "formula", "-version", version, "-dir", dir); err == nil || !strings.Contains(err.Error(), "not a release tag") {
			t.Errorf("version %q: %v", version, err)
		}
	}
	if _, err := runRelease(t, "formula", "-version", sampleVersion, "-dir", dir, "-repo", "acme"); err == nil {
		t.Error("accepted a repository without an owner")
	}
	if _, err := runRelease(t, "formula", "-version", sampleVersion); err == nil {
		t.Error("accepted a missing -dir")
	}
	if _, err := runRelease(t, "nope"); err == nil {
		t.Error("accepted an unknown command")
	}
}

func TestBuildArchives(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is required")
	}
	if archiveTime.Year() < 1980 {
		t.Fatalf("archiveTime %v precedes 1980, which zip cannot represent; archives need a fixed zip-safe time to stay reproducible", archiveTime)
	}
	out := t.TempDir()
	t.Chdir("../..")
	if _, err := runRelease(t, "build", "-version", "v0.0.1-test.1", "-out", out, "-package", "./scripts/release/testdata/hello"); err != nil {
		t.Fatal(err)
	}
	if _, err := runRelease(t, "verify", "-version", "v0.0.1-test.1", "-dir", out); err != nil {
		t.Fatal(err)
	}
	r, err := loadRelease("v0.0.1-test.1", "acme/example", out)
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range targets {
		path := filepath.Join(out, target.archive(r.version))
		names, mode := archiveNames(t, path, target.binary())
		if !slices.Equal(names, []string{target.binary(), "LICENSE", "README.md"}) {
			t.Errorf("%s holds %v", path, names)
		}
		if target.goos != "windows" && mode&0o111 == 0 {
			t.Errorf("%s binary is not executable: %v", path, mode)
		}
	}
	if _, err := runRelease(t, "build", "-version", "v0.0.1-test.1", "-out", out, "-package", "./scripts/release/testdata/hello"); err == nil {
		t.Error("build overwrote a non-empty output directory")
	}
}

func archiveNames(t *testing.T, path, binary string) ([]string, os.FileMode) {
	t.Helper()
	var names []string
	var mode os.FileMode
	if strings.HasSuffix(path, ".zip") {
		zr, err := zip.OpenReader(path)
		if err != nil {
			t.Fatal(err)
		}
		defer zr.Close()
		for _, f := range zr.File {
			names = append(names, f.Name)
		}
		return names, mode
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	gz, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	for {
		header, err := tr.Next()
		if err == io.EOF {
			return names, mode
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, header.Name)
		if header.Name == binary {
			mode = header.FileInfo().Mode()
		}
	}
}

func TestGitHubRelease(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script in place of gh")
	}
	for _, test := range []struct {
		version string
		pre     bool
	}{{sampleVersion, false}, {"v1.5.0-rc.1", true}} {
		dir := t.TempDir()
		sample := sampleRelease(t)
		if test.version != sampleVersion {
			sample = t.TempDir()
			sums := map[string]string{}
			for _, target := range targets {
				name := target.archive(test.version)
				path := filepath.Join(sample, name)
				if err := os.WriteFile(path, []byte(name), 0o644); err != nil {
					t.Fatal(err)
				}
				sums[name], _ = fileSHA256(path)
			}
			if err := os.WriteFile(filepath.Join(sample, checksumsFile), formatChecksums(sums), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		gh := filepath.Join(dir, "gh")
		record := filepath.Join(dir, "args")
		if err := os.WriteFile(gh, []byte("#!/bin/sh\nfor arg; do printf '%s\\n' \"$arg\"; done > \""+record+"\"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := runRelease(t, "github-release", "-version", test.version, "-dir", sample, "-repo", "acme/example", "-gh", gh); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(record)
		if err != nil {
			t.Fatal(err)
		}
		args := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
		want := []string{"release", "create", test.version, "--repo", "acme/example", "--verify-tag", "--title", test.version, "--generate-notes"}
		if test.pre {
			want = append(want, "--prerelease")
		}
		for _, target := range targets {
			want = append(want, filepath.Join(sample, target.archive(test.version)))
		}
		want = append(want, filepath.Join(sample, checksumsFile))
		if !slices.Equal(args, want) {
			t.Fatalf("gh args:\n%q\nwant:\n%q", args, want)
		}
	}
}

func TestPublishTap(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is required")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	remote := filepath.Join(t.TempDir(), "tap.git")
	if out, err := exec.Command("git", "init", "--quiet", "--bare", "--initial-branch=main", remote).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	dir := sampleRelease(t)
	publish := func() string {
		t.Helper()
		var out bytes.Buffer
		if err := run(t.Context(), []string{"publish", "-version", sampleVersion, "-dir", dir, "-tap", "acme/homebrew-example", "-remote", remote}, &out, io.Discard, func(string) string { return "" }); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	if got := publish(); !strings.Contains(got, "updated Formula/metronome.rb and bucket/metronome.json in acme/homebrew-example to v1.4.2") {
		t.Fatal(got)
	}
	checkout := filepath.Join(t.TempDir(), "checkout")
	if out, err := exec.Command("git", "clone", "--quiet", remote, checkout).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	r, err := loadRelease(sampleVersion, "playlist-tech/metronome", dir)
	if err != nil {
		t.Fatal(err)
	}
	formula, _ := r.formula()
	manifest, _ := r.scoopManifest()
	for path, want := range map[string]string{formulaPath: formula, manifestPath: manifest} {
		got, err := os.ReadFile(filepath.Join(checkout, path))
		if err != nil || string(got) != want {
			t.Fatalf("%s on the tap: %v\n%s", path, err, got)
		}
	}
	subject, err := exec.Command("git", "-C", checkout, "log", "-1", "--format=%s %D").Output()
	if err != nil || !strings.HasPrefix(string(subject), "metronome v1.4.2 HEAD -> main") {
		t.Fatalf("tap commit: %q %v", subject, err)
	}
	if got := publish(); !strings.Contains(got, "already points at v1.4.2") {
		t.Fatal(got)
	}
}

func TestPublishTapSkipsPrereleaseAndNeedsToken(t *testing.T) {
	r := &release{version: "v1.5.0-rc.1", repo: "acme/example"}
	var out bytes.Buffer
	if err := r.publishTap(t.Context(), "acme/homebrew-example", "/nonexistent", "", &out); err != nil || !strings.Contains(out.String(), "prerelease") {
		t.Fatalf("%v: %s", err, &out)
	}
	r.version = sampleVersion
	if err := r.publishTap(t.Context(), "acme/homebrew-example", "", "", &out); err == nil || !strings.Contains(err.Error(), "TAP_TOKEN is not set") {
		t.Fatal(err)
	}
}

func TestTapTokenReachesGitOnlyThroughGitConfigEnvNeverArgumentsOrOutput(t *testing.T) {
	const token = "ghs_exampletoken"
	t.Setenv("TAP_TOKEN", token)
	env := tapEnv(token)
	header := "GIT_CONFIG_VALUE_1=AUTHORIZATION: basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+token))
	if !slices.Contains(env, header) || !slices.Contains(env, "GIT_CONFIG_KEY_1=http.https://github.com/.extraheader") {
		t.Fatalf("token header not configured: %q", env)
	}
	if slices.Contains(env, "TAP_TOKEN="+token) {
		t.Fatal("TAP_TOKEN passed through to git; the token must reach git only through GIT_CONFIG_* variables")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is required")
	}
	dir := sampleRelease(t)
	r, err := loadRelease(sampleVersion, "acme/example", dir)
	if err != nil {
		t.Fatal(err)
	}
	err = r.publishTap(t.Context(), "acme/homebrew-example", filepath.Join(t.TempDir(), "missing", token), token, io.Discard)
	if err == nil || strings.Contains(err.Error(), token) || !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("clone error was not redacted: %v", err)
	}
}
