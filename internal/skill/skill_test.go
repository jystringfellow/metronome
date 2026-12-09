package skill

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func prose() []Entry { return []Entry{{Path: "SKILL.md", Mode: 0100644, Data: []byte("hello\n")}} }
func mustBuild(t *testing.T, entries []Entry) Blob {
	t.Helper()
	b, err := Build(entries, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	return b
}
func TestDigest(t *testing.T) {
	d, err := Digest(prose())
	if err != nil {
		t.Fatal(err)
	}
	const want = "sha256:3f401fe5e348cddeca06b004a72dc8358d4666b353979d8b8ae1de3961817e46"
	if d != want {
		t.Fatalf("big-endian record digest: want %s, got %s", want, d)
	}
	entries := append(prose(), Entry{Path: "a", Mode: 0100755, Data: []byte("body")})
	first := mustBuild(t, entries)
	entries[0], entries[1] = entries[1], entries[0]
	second := mustBuild(t, entries)
	if first.Digest != second.Digest || !bytes.Equal(first.Archive, second.Archive) {
		t.Fatal("order changed canonical output")
	}
	for _, change := range []Entry{{Path: "renamed", Mode: 0100644, Data: []byte("hello\n")}, {Path: "SKILL.md", Mode: 0100755, Data: []byte("hello\n")}, {Path: "SKILL.md", Mode: 0100644, Data: []byte("hello!")}, {Path: "SKILL.md", Mode: 0120000, Data: []byte("target")}} {
		changed, err := Digest([]Entry{change})
		if err != nil || changed == d {
			t.Fatalf("change not hashed: %v", err)
		}
	}
	a := mustBuild(t, []Entry{{Path: "link", Mode: 0120000, Data: []byte("a")}})
	b := mustBuild(t, []Entry{{Path: "link", Mode: 0120000, Data: []byte("b")}})
	if a.Digest == b.Digest {
		t.Fatal("symlink target ignored")
	}
}
func TestTreeRules(t *testing.T) {
	for _, tc := range []struct {
		name    string
		entries []Entry
		want    error
	}{
		{"escape", []Entry{{Path: "link", Mode: 0120000, Data: []byte("../outside")}}, ErrSymlink},
		{"absolute link", []Entry{{Path: "link", Mode: 0120000, Data: []byte("/outside")}}, ErrSymlink},
		{"cycle", []Entry{{Path: "a", Mode: 0120000, Data: []byte("b")}, {Path: "b", Mode: 0120000, Data: []byte("a")}}, ErrSymlink},
		{"intermediate escape", []Entry{{Path: "a", Mode: 0120000, Data: []byte("b/../../outside")}, {Path: "b", Mode: 0120000, Data: []byte(".")}}, ErrSymlink},
		{"case alias escape", []Entry{{Path: "B", Mode: 0120000, Data: []byte(".")}, {Path: "a", Mode: 0120000, Data: []byte("b/../outside")}}, ErrSymlink},
		{"Unicode alias escape", []Entry{{Path: "é", Mode: 0120000, Data: []byte(".")}, {Path: "a", Mode: 0120000, Data: []byte("e\u0301/../outside")}}, ErrSymlink},
		{"ambiguous target", []Entry{{Path: "B", Mode: 0120000, Data: []byte(".")}, {Path: "a", Mode: 0120000, Data: []byte("B./../outside")}}, ErrSymlink},
		{"submodule", []Entry{{Path: "sub", Mode: 0160000}}, ErrSubmodule},
		{"lfs", []Entry{{Path: "large", Mode: 0100644, Data: []byte("version https://git-lfs.github.com/spec/v1\noid sha256:abc\nsize 4\n")}}, ErrLFS},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Build(tc.entries, Limits{})
			if !errors.Is(err, tc.want) {
				t.Fatalf("want %v, got %v", tc.want, err)
			}
		})
	}
	for _, p := range []string{"/absolute", "../escape", "a/../b", "a//b", "a/./b", `a\b`, `C:/x`, "x\x00", "\xff", strings.Repeat("a", 256), strings.Repeat("a/", 2048) + "a"} {
		_, err := Build([]Entry{{Path: p, Mode: 0100644}}, Limits{})
		if !errors.Is(err, ErrPath) {
			t.Fatalf("accepted path %q: %v", p, err)
		}
	}
	for _, pair := range [][2]string{{"a", "a"}, {"A", "a"}, {"é", "e\u0301"}, {"Dir/a", "dir/b"}, {"a", "a/b"}, {"Straße", "STRASSE"}} {
		_, err := Build([]Entry{{Path: pair[0], Mode: 0100644}, {Path: pair[1], Mode: 0100644}}, Limits{})
		if !errors.Is(err, ErrPath) {
			t.Fatalf("accepted collision %q: %v", pair, err)
		}
	}
	mustBuild(t, []Entry{{Path: "B", Mode: 0120000, Data: []byte(".")}, {Path: "a", Mode: 0120000, Data: []byte("B/B/B/B/file")}})
	mustBuild(t, []Entry{{Path: "dir/file", Mode: 0100644, Data: []byte("text")}, {Path: "dir/link", Mode: 0120000, Data: []byte("../dir/file")}})
}
func TestScriptDetection(t *testing.T) {
	for _, ext := range strings.Fields(".py .pyw .pyc .sh .bash .zsh .fish .js .jsx .mjs .cjs .ts .tsx .rb .ps1 .psm1 .psd1 .bat .cmd .com .jar .class .exe .dll .so .dylib .wasm .pl .pm .php .lua .r .vbs .vbe .wsf .msi .scr .app .deb .rpm .bin") {
		t.Run(ext, func(t *testing.T) {
			if !script("ref/file"+strings.ToUpper(ext), 0100644, nil) {
				t.Fatal("extension missed")
			}
		})
	}
	for _, tc := range []struct {
		p    string
		mode uint32
		b    []byte
	}{
		{"scripts/plain", 0100644, nil}, {"nested/scripts/plain", 0100644, nil}, {"run", 0100755, nil},
		{"plain", 0100644, []byte("#!/bin/sh")}, {"bom", 0100644, []byte("\xef\xbb\xbf#!/bin/sh")},
		{"elf", 0100644, []byte("\x7fELF")}, {"pe", 0100644, []byte("MZ")},
		{"mach", 0100644, []byte{0xfe, 0xed, 0xfa, 0xce}}, {"mach64", 0100644, []byte{0xcf, 0xfa, 0xed, 0xfe}},
		{"fat", 0100644, []byte{0xca, 0xfe, 0xba, 0xbe}}, {"fat64", 0100644, []byte{0xbf, 0xba, 0xfe, 0xca}},
		{"Makefile", 0100644, nil}, {"nested/package.json", 0100644, nil}, {".mcp.json", 0100644, nil},
		{".claude.json", 0100644, nil}, {".kiro/settings/mcp.json", 0100644, nil}, {".claude/settings.local.json", 0100644, nil}, {"x/.codex/config.toml", 0100644, nil}, {".github/hooks/pre", 0100644, nil},
		{".vscode/mcp.json", 0100644, nil}, {".gemini/settings.json", 0100644, nil}, {".cursor/mcp.json", 0100644, nil},
	} {
		t.Run(tc.p, func(t *testing.T) {
			if !script(tc.p, tc.mode, tc.b) {
				t.Fatal("detector missed")
			}
		})
	}
	for _, p := range []string{"SKILL.md", "references/guide.md", "descriptions/plain"} {
		if script(p, 0100644, []byte("ordinary prose")) {
			t.Fatalf("false positive %s", p)
		}
	}
}
func TestGuidance(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want int
	}{
		{"CRLF name", "---\r\nname: " + strings.Repeat("é", 65) + "\r\n---\r\nbody", 1},
		{"invalid metadata", "---\nname: [broken\n---\nbody", 0},
		{"front matter EOF", "---\nname: " + strings.Repeat("é", 65) + "\n---", 1},
		{"500 lines", strings.Repeat("x\n", 500), 0}, {"501 lines", strings.Repeat("x\n", 501), 1},
		{"500 lines without final newline", strings.Repeat("x\n", 499) + "x", 0}, {"501 without final newline", strings.Repeat("x\n", 500) + "x", 1},
		{"5000 tokens", strings.Repeat("x", 20000), 0}, {"5001 tokens", strings.Repeat("x", 20001), 1},
		{"name limit", "---\nname: " + strings.Repeat("é", 64) + "\n---\nbody", 0},
		{"name over", "---\nname: " + strings.Repeat("é", 65) + "\n---\nbody", 1},
		{"description limit", "---\ndescription: " + strings.Repeat("é", 1024) + "\n---\nbody", 0},
		{"description over", "---\ndescription: " + strings.Repeat("é", 1025) + "\n---\nbody", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := mustBuild(t, []Entry{{Path: "SKILL.md", Mode: 0100644, Data: []byte(tc.body)}})
			if len(b.Warnings) != tc.want {
				t.Fatalf("warnings: %+v", b.Warnings)
			}
		})
	}
}
func TestArchiveBounds(t *testing.T) {
	entries := prose()
	b := mustBuild(t, entries)
	for _, l := range []Limits{{MaxBytes: b.Size - 1}, {MaxExpanded: 5}, {MaxEntries: 1}} {
		input := entries
		if l.MaxEntries == 1 {
			input = append(append([]Entry(nil), entries...), Entry{Path: "second", Mode: 0100644})
		}
		got, err := Build(input, l)
		var size *SizeError
		if !errors.As(err, &size) || size.Actual <= size.Limit || len(size.Largest) == 0 || got.Archive != nil {
			t.Fatalf("partial or missing refusal: %+v %v", got, err)
		}
	}
	if _, err := Build(entries, Limits{MaxBytes: b.Size, MaxExpanded: 6, MaxEntries: 1}); err != nil {
		t.Fatal(err)
	}
	noise := make([]byte, 32768)
	r := rand.New(rand.NewPCG(1, 2))
	for i := range noise {
		noise[i] = byte(r.Uint32())
	}
	got, err := Build([]Entry{{Path: "noise", Mode: 0100644, Data: noise}}, Limits{MaxBytes: 1000, MaxExpanded: 40000})
	if !errors.Is(err, ErrLimit) || got.Archive != nil {
		t.Fatal("compressed overflow accepted")
	}
	if err := Verify(b, Limits{MaxBytes: b.Size - 1}); !errors.Is(err, ErrLimit) {
		t.Fatalf("verify cap: %v", err)
	}
}
func tarBytes(t *testing.T, headers []*tar.Header, data [][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for i, h := range headers {
		if h.Mode == 0 {
			h.Mode = 0644
		}
		if h.Typeflag == 0 {
			h.Typeflag = tar.TypeReg
		}
		if h.Typeflag == tar.TypeReg {
			h.Size = int64(len(data[i]))
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if len(data[i]) > 0 {
			if _, err := tw.Write(data[i]); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
func unpackRefused(t *testing.T, raw []byte, l Limits) {
	t.Helper()
	dest := filepath.Join(unpackTempDir(t), "out")
	if err := Unpack(bytes.NewReader(raw), mustBuild(t, prose()).Digest, "", dest, l); err == nil {
		t.Fatal("unsafe archive accepted")
	}
	if _, err := os.Lstat(dest); !os.IsNotExist(err) {
		t.Fatal("partial destination published")
	}
}
func TestUnpack(t *testing.T) {
	entries := append(prose(), Entry{Path: "dir/readme", Mode: 0100755, Data: []byte("text")}, Entry{Path: "dir/link", Mode: 0120000, Data: []byte("../SKILL.md")})
	b := mustBuild(t, entries)
	dest := filepath.Join(unpackTempDir(t), "out")
	if err := Verify(b, Limits{}); err != nil {
		t.Fatal(err)
	}
	if err := Unpack(bytes.NewReader(b.Archive), b.Digest, b.ArchiveSHA256, dest, Limits{}); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(filepath.Join(dest, "dir/link"))
	if err != nil || string(content) != "hello\n" {
		t.Fatalf("symlink roundtrip: %v", err)
	}
	if err := Unpack(bytes.NewReader(b.Archive), b.Digest, b.ArchiveSHA256, dest, Limits{}); err == nil {
		t.Fatal("existing destination accepted")
	}
	unsorted := tarBytes(t, []*tar.Header{{Name: "z"}, {Name: "a"}}, [][]byte{[]byte("z"), []byte("a")})
	d, err := Digest([]Entry{{Path: "a", Mode: 0100644, Data: []byte("a")}, {Path: "z", Mode: 0100644, Data: []byte("z")}})
	if err != nil {
		t.Fatal(err)
	}
	if err := Unpack(bytes.NewReader(unsorted), d, Hash(unsorted), filepath.Join(unpackTempDir(t), "out"), Limits{}); err != nil {
		t.Fatalf("unsorted archive with canonical digest refused: %v", err)
	}
	for _, change := range []func(*Blob){func(b *Blob) { b.Digest = Hash([]byte("wrong")) }, func(b *Blob) { b.Size++ }, func(b *Blob) { b.ScriptBearing = !b.ScriptBearing }, func(b *Blob) { b.ArchiveSHA256 = Hash(nil) }, func(b *Blob) { b.Archive = append([]byte(nil), b.Archive...); b.Archive[len(b.Archive)-5] ^= 1 }} {
		changed := b
		change(&changed)
		if err := Verify(changed, Limits{}); err == nil {
			t.Fatal("tampered blob accepted")
		}
	}
	for _, raw := range [][]byte{b.Archive[:len(b.Archive)-1], append(append([]byte(nil), b.Archive...), b.Archive...), append(append([]byte(nil), b.Archive...), 1)} {
		unpackRefused(t, raw, Limits{})
	}
	parent := unpackTempDir(t)
	link := filepath.Join(unpackTempDir(t), "parent")
	if err := os.Symlink(parent, link); err != nil {
		t.Skip("platform prohibits symlinks")
	}
	if err := Unpack(bytes.NewReader(b.Archive), b.Digest, b.ArchiveSHA256, filepath.Join(link, "out"), Limits{}); !errors.Is(err, ErrPath) {
		t.Fatalf("symlink parent: %v", err)
	}
}
func TestUnpackMaliciousHeaders(t *testing.T) {
	for _, name := range []string{"/outside", "../outside", "a/../../outside", `a\outside`, `C:/outside`, `\\host\outside`, "a/./b"} {
		t.Run(name, func(t *testing.T) {
			unpackRefused(t, tarBytes(t, []*tar.Header{{Name: name}}, [][]byte{nil}), Limits{})
		})
	}
	for _, typ := range []byte{tar.TypeLink, tar.TypeChar, tar.TypeBlock, tar.TypeFifo, tar.TypeDir} {
		t.Run(fmt.Sprint(typ), func(t *testing.T) {
			unpackRefused(t, tarBytes(t, []*tar.Header{{Name: "bad", Typeflag: typ, Linkname: "target"}}, [][]byte{nil}), Limits{})
		})
	}
	for _, names := range [][2]string{{"a", "a"}, {"A", "a"}, {"é", "e\u0301"}, {"Dir/a", "dir/b"}} {
		unpackRefused(t, tarBytes(t, []*tar.Header{{Name: names[0]}, {Name: names[1]}}, [][]byte{nil, nil}), Limits{})
	}
	for _, reverse := range []bool{false, true} {
		headers := []*tar.Header{{Name: "link", Typeflag: tar.TypeSymlink, Mode: 0777, Linkname: "safe"}, {Name: "link/child"}}
		if reverse {
			headers[0], headers[1] = headers[1], headers[0]
		}
		unpackRefused(t, tarBytes(t, headers, [][]byte{nil, nil}), Limits{})
	}
	unpackRefused(t, tarBytes(t, []*tar.Header{{Name: "link", Typeflag: tar.TypeSymlink, Mode: 0777, Linkname: "../../outside"}}, [][]byte{nil}), Limits{})
	for _, format := range []tar.Format{tar.FormatPAX, tar.FormatGNU} {
		unpackRefused(t, tarBytes(t, []*tar.Header{{Name: strings.Repeat("x", 150) + "/../../outside", Format: format}}, [][]byte{nil}), Limits{})
	}
	bomb := tarBytes(t, []*tar.Header{{Name: "bomb"}}, [][]byte{make([]byte, 1<<20)})
	unpackRefused(t, bomb, Limits{MaxBytes: 4096, MaxExpanded: 8192})
	unpackRefused(t, tarBytes(t, []*tar.Header{{Name: "a"}, {Name: "b"}}, [][]byte{nil, nil}), Limits{MaxEntries: 1})
	unpackRefused(t, tarBytes(t, []*tar.Header{{Name: "mode", Mode: 04755}}, [][]byte{nil}), Limits{})
	raw := mustBuild(t, prose()).Archive
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := io.ReadAll(gz)
	gz.Close()
	if err != nil {
		t.Fatal(err)
	}
	var hidden bytes.Buffer
	w := gzip.NewWriter(&hidden)
	w.Write(append(plain, []byte("hidden")...))
	w.Close()
	unpackRefused(t, hidden.Bytes(), Limits{})
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
	b, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("fixture git %v: %s %v", args, b, err)
	}
	return strings.TrimSpace(string(b))
}
func repository(t *testing.T) (string, string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	dir := t.TempDir()
	git(t, dir, "init")
	if err := os.Mkdir(filepath.Join(dir, "skill"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "skill/SKILL.md"), []byte("hello\n"), 0644); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", ".")
	git(t, dir, "-c", "user.name=Example", "-c", "user.email=example@example.com", "commit", "-m", "fixture")
	return dir, git(t, dir, "rev-parse", "HEAD")
}
func fileURL(p string) string { return (&url.URL{Scheme: "file", Path: filepath.ToSlash(p)}).String() }
func TestFetch(t *testing.T) {
	dir, sha := repository(t)
	opts := FetchOptions{URL: fileURL(dir), Commit: sha, Path: "skill"}
	first, err := Fetch(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	second, err := Fetch(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(first, second) || first.Digest != mustBuild(t, prose()).Digest {
		t.Fatal("repeated fetch changed output")
	}
	for _, change := range []func(*FetchOptions){func(o *FetchOptions) { o.Commit = "HEAD" }, func(o *FetchOptions) { o.Commit = strings.Repeat("a", 40) }, func(o *FetchOptions) { o.Path = "../bad" }, func(o *FetchOptions) { o.Path = "missing" }, func(o *FetchOptions) { o.Path = "skill/SKILL.md" }, func(o *FetchOptions) { o.Limits.MaxExpanded = 1 }, func(o *FetchOptions) { o.TokenEnv = "UNSET_SKILL_TOKEN" }} {
		changed := opts
		change(&changed)
		got, err := Fetch(t.Context(), changed)
		if err == nil || got.Archive != nil {
			t.Fatal("invalid fetch produced archive")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Fetch(ctx, opts); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
}
func TestFetchTreeRefusals(t *testing.T) {
	for _, tc := range []struct {
		name string
		want error
	}{{"lfs", ErrLFS}, {"link", ErrSymlink}, {"submodule", ErrSubmodule}} {
		t.Run(tc.name, func(t *testing.T) {
			dir, sha := repository(t)
			switch tc.name {
			case "lfs":
				os.WriteFile(filepath.Join(dir, "skill/pointer"), []byte("version https://git-lfs.github.com/spec/v1\n"), 0644)
				git(t, dir, "add", ".")
			case "link":
				if err := os.Symlink("../../escape", filepath.Join(dir, "skill/link")); err != nil {
					t.Skip("platform prohibits symlinks")
				}
				git(t, dir, "add", ".")
			case "submodule":
				git(t, dir, "update-index", "--add", "--cacheinfo", "160000,"+sha+",skill/sub")
			}
			git(t, dir, "-c", "user.name=Example", "-c", "user.email=example@example.com", "commit", "-m", "fixture")
			_, err := Fetch(t.Context(), FetchOptions{URL: fileURL(dir), Commit: git(t, dir, "rev-parse", "HEAD"), Path: "skill"})
			if !errors.Is(err, tc.want) {
				t.Fatalf("want %v got %v", tc.want, err)
			}
		})
	}
}
func TestGitEnvironment(t *testing.T) {
	for _, name := range []string{"GIT_ASKPASS", "GIT_SSH_COMMAND", "GIT_PROXY_COMMAND", "GIT_TRACE", "GIT_CONFIG_COUNT", "EXAMPLE_SKILL_TOKEN"} {
		t.Setenv(name, "poison")
	}
	raw := "https://example.com/acme/skills.git"
	header := "Authorization: Basic sentinel"
	env := gitEnv(t.TempDir(), raw, "https", header)
	values := map[string]string{}
	for _, v := range env {
		parts := strings.SplitN(v, "=", 2)
		values[parts[0]] = parts[1]
	}
	for _, name := range []string{"GIT_ASKPASS", "GIT_SSH_COMMAND", "GIT_PROXY_COMMAND", "GIT_TRACE", "EXAMPLE_SKILL_TOKEN"} {
		if _, ok := values[name]; ok {
			t.Fatal("inherited unsafe environment")
		}
	}
	count, ok := values["GIT_CONFIG_COUNT"]
	if !ok || count != "6" {
		t.Fatal("missing isolated git config")
	}
	configs := map[string]string{}
	for i := 0; i < 6; i++ {
		configs[values[fmt.Sprintf("GIT_CONFIG_KEY_%d", i)]] = values[fmt.Sprintf("GIT_CONFIG_VALUE_%d", i)]
	}
	for k, v := range map[string]string{"http.followRedirects": "false", "http." + raw + ".extraheader": header, "protocol.allow": "never", "protocol.https.allow": "always", "credential.helper": ""} {
		if got, ok := configs[k]; !ok || got != v {
			t.Fatalf("missing config %s", k)
		}
	}
	cmd := gitCommand(t.Context(), t.TempDir(), env, "fetch", "--", raw, strings.Repeat("a", 40))
	for _, arg := range cmd.Args {
		if strings.Contains(arg, "sentinel") {
			t.Fatal("credential in argv")
		}
	}
	for _, raw := range []string{"http://example.com/acme.git", "file:///tmp/repo"} {
		if _, err := sourceURL(raw, "UNSET_TOKEN"); err == nil {
			t.Fatal("token_env accepted for insecure scheme")
		}
	}
	for _, raw := range []string{"ssh://example.com/repo", "git://example.com/repo", "ext::command", "https://user:pass@example.com/repo", "https://example.com/repo?x=y", "https://example.com/repo\n", "file://example.com/repo", "https:example.com/repo", "/tmp/repo"} {
		if _, err := sourceURL(raw, ""); err == nil {
			t.Fatalf("accepted URL %q", raw)
		}
	}
}
func TestGitRedirectRefusalAndSecrecy(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	var targetRequests, sourceHeaders atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { targetRequests.Add(1); w.WriteHeader(403) }))
	defer target.Close()
	token := "synthetic-credential-for-test"
	encoded := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
	header := "Authorization: Basic " + encoded
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Basic "+encoded {
			sourceHeaders.Add(1)
		}
		http.Redirect(w, r, target.URL+"/stolen", http.StatusFound)
	}))
	defer source.Close()
	dir := t.TempDir()
	raw := source.URL + "/repo.git"
	env := gitEnv(dir, raw, "http", header)
	if err := gitRun(t.Context(), dir, env, "init", "--bare", "."); err != nil {
		t.Fatal(err)
	}
	err := gitRun(t.Context(), dir, env, "fetch", "--", raw, strings.Repeat("a", 40))
	if err == nil || sourceHeaders.Load() == 0 || targetRequests.Load() != 0 {
		t.Fatal("redirect was followed or scoped header was not tested")
	}
	for _, secret := range []string{token, encoded, header} {
		if strings.Contains(err.Error(), secret) {
			t.Fatal("error leaked credential")
		}
	}
	stalled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer stalled.Close()
	_, err = Fetch(t.Context(), FetchOptions{URL: stalled.URL + "/repo.git", Commit: strings.Repeat("a", 40), Timeout: 100 * time.Millisecond})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("fetch deadline: %v", err)
	}
}

func unpackTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestFetchMetadataBoundsBeforeBlobs(t *testing.T) {
	dir, _ := repository(t)
	last := "z\tlast\nfile"
	if runtime.GOOS == "windows" {
		last = "z last file"
	}
	for name, body := range map[string][]byte{"a first": make([]byte, 10), last: make([]byte, 20)} {
		if err := os.WriteFile(filepath.Join(dir, "skill", name), body, 0644); err != nil {
			t.Fatal(err)
		}
	}
	git(t, dir, "add", ".")
	git(t, dir, "-c", "user.name=Example", "-c", "user.email=example@example.com", "commit", "-m", "fixture")
	sha := git(t, dir, "rev-parse", "HEAD")
	env := gitEnv(t.TempDir(), fileURL(dir), "file", "")
	for _, tc := range []struct {
		limits Limits
		kind   string
		actual int64
	}{
		{Limits{MaxExpanded: 5}, "expanded bytes", 36},
		{Limits{MaxEntries: 1}, "entries", 3},
	} {
		l, err := ResolveLimits(tc.limits)
		if err != nil {
			t.Fatal(err)
		}
		entries, _, err := treeMetadata(t.Context(), dir, env, sha+":skill", l)
		var size *SizeError
		if !errors.As(err, &size) || size.Kind != tc.kind || size.Actual != tc.actual || len(entries) != 0 || len(size.Largest) == 0 || !strings.Contains(size.Largest[0], "(20)") {
			t.Fatalf("metadata refusal: %+v %v", size, err)
		}
		files, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, file := range files {
			if strings.HasPrefix(file.Name(), "blob-") {
				t.Fatal("blob read before metadata refusal")
			}
		}
	}
}

func TestExpandedReaderInt64Boundary(t *testing.T) {
	for _, start := range []int64{0, math.MaxInt64 - 1, math.MaxInt64} {
		reader := expandedReader{r: strings.NewReader("xx"), n: start, limit: math.MaxInt64}
		n, err := reader.Read(make([]byte, 2))
		if start == 0 {
			if err != nil || n != 2 || reader.n != 2 {
				t.Fatalf("maximum budget read: n=%d count=%d err=%v", n, reader.n, err)
			}
		} else {
			if !errors.Is(err, ErrLimit) || reader.n != math.MaxInt64 {
				t.Fatalf("overflow boundary: n=%d count=%d err=%v", n, reader.n, err)
			}
			if n, err := reader.Read(make([]byte, 1)); n != 0 || !errors.Is(err, ErrLimit) {
				t.Fatalf("overflow reader resumed: %d %v", n, err)
			}
		}
	}
	limits, err := ResolveLimits(Limits{MaxExpanded: math.MaxInt64 - 16384 - 1024, MaxEntries: 1})
	if err != nil {
		t.Fatal(err)
	}
	b := mustBuild(t, prose())
	if err := Unpack(bytes.NewReader(b.Archive), b.Digest, b.ArchiveSHA256, filepath.Join(unpackTempDir(t), "out"), limits); err != nil {
		t.Fatalf("maximum expanded-stream budget refused: %v", err)
	}
}

func TestUnpackRegularFiles(t *testing.T) {
	b := mustBuild(t, prose())
	dest := filepath.Join(unpackTempDir(t), "out")
	if err := Unpack(bytes.NewReader(b.Archive), b.Digest, b.ArchiveSHA256, dest, Limits{}); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(filepath.Join(dest, "SKILL.md"))
	if err != nil || string(content) != "hello\n" {
		t.Fatalf("published regular file: %q %v", content, err)
	}
}

func TestArchiveExtendedHeadersHitStreamBudgetBeforeDigestCheck(t *testing.T) {
	for _, typ := range []byte{tar.TypeXHeader, tar.TypeGNULongName, tar.TypeGNULongLink} {
		t.Run(fmt.Sprint(typ), func(t *testing.T) {
			var plain bytes.Buffer
			tw := tar.NewWriter(&plain)
			payload := bytes.Repeat([]byte("x"), 64<<10)
			if err := tw.WriteHeader(&tar.Header{Name: "extension", Mode: 0644, Size: int64(len(payload))}); err != nil {
				t.Fatal(err)
			}
			if _, err := tw.Write(payload); err != nil {
				t.Fatal(err)
			}
			if err := tw.Close(); err != nil {
				t.Fatal(err)
			}
			raw := plain.Bytes()
			raw[156] = typ
			for i := 148; i < 156; i++ {
				raw[i] = ' '
			}
			var sum int
			for _, b := range raw[:512] {
				sum += int(b)
			}
			copy(raw[148:156], fmt.Sprintf("%06o\x00 ", sum))
			var compressed bytes.Buffer
			gz := gzip.NewWriter(&compressed)
			if _, err := gz.Write(raw); err != nil {
				t.Fatal(err)
			}
			if err := gz.Close(); err != nil {
				t.Fatal(err)
			}
			_, cleanup, err := readArchive(bytes.NewReader(compressed.Bytes()), Limits{MaxBytes: 4096, MaxExpanded: 1024, MaxEntries: 1})
			defer cleanup()
			if !errors.Is(err, ErrLimit) {
				t.Fatalf("framing bomb did not hit resource limit: %v", err)
			}
		})
	}
}

func TestValidRefAcceptsFullSHAOrSingleRefspecName(t *testing.T) {
	for _, ref := range []string{"main", "HEAD", "release/v1.2", "v1.0", strings.Repeat("a", 40)} {
		if !ValidRef(ref) {
			t.Errorf("%q refused: a full commit SHA or a branch, tag or HEAD name must be accepted", ref)
		}
	}
	for _, ref := range []string{"", "-main", "a..b", "main:other", "main^", "a b", "@", "x@{1}", "dir/", "/dir", "a.lock", "a//b", "ref\x00", "naïve"} {
		if ValidRef(ref) {
			t.Errorf("%q accepted: only names Git can fetch as a single refspec source are valid", ref)
		}
	}
}
