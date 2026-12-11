package skill

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const DefaultFetchTimeout = 2 * time.Minute

type FetchOptions struct {
	Getenv                      func(string) string
	URL, Commit, Path, TokenEnv string
	Token                       string
	Limits                      Limits
	Timeout                     time.Duration
}

func (o FetchOptions) credential() string {
	if o.Token != "" {
		return "token"
	}
	return o.TokenEnv
}

func sourceURL(raw, tokenEnv string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Opaque != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.IndexFunc(raw, unicode.IsControl) >= 0 || strings.Contains(raw, "\\") {
		return "", fmt.Errorf("invalid skill source URL")
	}
	switch u.Scheme {
	case "https", "http":
		if u.Host == "" || u.Path == "" || !strings.HasPrefix(u.Path, "/") {
			return "", fmt.Errorf("invalid skill source URL")
		}
	case "file":
		if u.Host != "" || !strings.HasPrefix(u.Path, "/") {
			return "", fmt.Errorf("invalid skill file URL")
		}
	default:
		return "", fmt.Errorf("unsupported skill source scheme")
	}
	if tokenEnv != "" && u.Scheme != "https" {
		return "", fmt.Errorf("token_env requires HTTPS")
	}
	return u.Scheme, nil
}

func gitEnv(home, raw, scheme, header string) []string {
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "XDG_CONFIG_HOME=" + home, "TMPDIR=" + home, "LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_TERMINAL_PROMPT=0"}
	if systemRoot := os.Getenv("SystemRoot"); systemRoot != "" {
		env = append(env, "SystemRoot="+systemRoot)
	}
	config := [][2]string{{"http.followRedirects", "false"}, {"protocol.allow", "never"}, {"protocol." + scheme + ".allow", "always"}, {"credential.helper", ""}, {"core.hooksPath", os.DevNull}}
	if header != "" {
		config = append(config, [2]string{"http." + raw + ".extraheader", header})
	}
	env = append(env, "GIT_CONFIG_COUNT="+strconv.Itoa(len(config)))
	for i, pair := range config {
		env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, pair[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, pair[1]))
	}
	return env
}
func gitCommand(ctx context.Context, dir string, env []string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stderr = io.Discard
	cmd.WaitDelay = time.Second
	isolateGitProcess(cmd)
	return cmd
}
func gitRun(ctx context.Context, dir string, env []string, args ...string) error {
	if err := gitCommand(ctx, dir, env, args...).Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("skill git operation failed")
	}
	return nil
}
func gitOutput(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	cmd := gitCommand(ctx, dir, env, args...)
	sink := &archiveSink{limit: 4096}
	cmd.Stdout = sink
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("skill git inspection failed")
	}
	if sink.count > 4096 {
		return "", fmt.Errorf("unexpected git output size")
	}
	return strings.TrimSpace(sink.String()), nil
}

func ValidCommit(s string) bool {
	b, err := hex.DecodeString(s)
	return len(s) == 40 && err == nil && len(b) == 20
}

func Fetch(ctx context.Context, opts FetchOptions) (Blob, error) {
	scheme, err := sourceURL(opts.URL, opts.credential())
	if err != nil {
		return Blob{}, err
	}
	if !ValidCommit(opts.Commit) {
		return Blob{}, fmt.Errorf("skill commit must be a full 40-character SHA")
	}
	if opts.Path != "" && opts.Path != "." && !validPath(opts.Path) {
		return Blob{}, ErrPath
	}
	limits, err := opts.Limits.normalized()
	if err != nil {
		return Blob{}, err
	}
	timeout := opts.Timeout
	if timeout == 0 {
		timeout = DefaultFetchTimeout
	}
	if timeout < 0 {
		return Blob{}, fmt.Errorf("invalid fetch timeout")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	dir, env, err := gitSession(ctx, opts, scheme)
	if err != nil {
		return Blob{}, err
	}
	defer os.RemoveAll(dir)
	if err = gitRun(ctx, dir, env, "fetch", "--no-tags", "--depth=1", "--", opts.URL, opts.Commit); err != nil {
		return Blob{}, err
	}
	resolved, err := gitOutput(ctx, dir, env, "rev-parse", "--verify", opts.Commit+"^{commit}")
	if err != nil {
		return Blob{}, err
	}
	if !strings.EqualFold(resolved, opts.Commit) {
		return Blob{}, ErrVerification
	}
	tree := opts.Commit + ":"
	if opts.Path != "." {
		tree += opts.Path
	}
	kind, err := gitOutput(ctx, dir, env, "cat-file", "-t", tree)
	if err != nil {
		return Blob{}, err
	}
	if kind != "tree" {
		return Blob{}, fmt.Errorf("skill path is not a tree")
	}
	entries, ids, err := treeMetadata(ctx, dir, env, tree, limits)
	if err != nil {
		return Blob{}, err
	}
	if err = fetchBlobs(ctx, dir, env, entries, ids); err != nil {
		return Blob{}, err
	}
	if ctx.Err() != nil {
		return Blob{}, ctx.Err()
	}
	blob, err := Build(entries, limits)
	if ctx.Err() != nil {
		return Blob{}, ctx.Err()
	}
	return blob, err
}
func gitSession(ctx context.Context, opts FetchOptions, scheme string) (string, []string, error) {
	header := ""
	if opts.Token != "" {
		header = "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+opts.Token))
	} else if opts.TokenEnv != "" {
		getenv := opts.Getenv
		if getenv == nil {
			getenv = os.Getenv
		}
		token := getenv(opts.TokenEnv)
		if token == "" {
			return "", nil, fmt.Errorf("skill source token is unavailable")
		}
		header = "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+token))
	}
	dir, err := os.MkdirTemp("", "metronome-skill-fetch-")
	if err != nil {
		return "", nil, err
	}
	env := gitEnv(dir, opts.URL, scheme, header)
	if err = gitRun(ctx, dir, env, "init", "--bare", "."); err != nil {
		os.RemoveAll(dir)
		return "", nil, err
	}
	return dir, env, nil
}
func treeMetadata(ctx context.Context, dir string, env []string, tree string, l Limits) ([]Entry, []string, error) {
	cmdCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := gitCommand(cmdCtx, dir, env, "ls-tree", "-r", "-l", "-z", tree)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, err
	}
	if err = cmd.Start(); err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, fmt.Errorf("skill git tree inspection failed")
	}
	var entries []Entry
	var ids []string
	var count, total int64
	var largest []Entry
	scan := bufio.NewScanner(out)
	scan.Split(nulRecords)
	scan.Buffer(make([]byte, 4096), 1<<20)
	for scan.Scan() {
		record := scan.Text()
		tab := strings.IndexByte(record, '\t')
		if tab < 0 {
			err = ErrVerification
			break
		}
		fields := strings.Fields(record[:tab])
		if len(fields) != 4 {
			err = ErrVerification
			break
		}
		mode, e := strconv.ParseUint(fields[0], 8, 32)
		if e != nil {
			err = ErrVerification
			break
		}
		if mode == 0160000 {
			err = fmt.Errorf("%w: %q", ErrSubmodule, record[tab+1:])
			break
		}
		if fields[1] != "blob" || !ValidCommit(fields[2]) {
			err = ErrVerification
			break
		}
		size, e := strconv.ParseInt(fields[3], 10, 64)
		if e != nil || size < 0 {
			err = ErrVerification
			break
		}
		entry := Entry{Path: record[tab+1:], Mode: uint32(mode), size: size, file: filepath.Join(dir, fmt.Sprintf("blob-%d", count))}
		count++
		largest = append(largest, entry)
		sort.Slice(largest, func(i, j int) bool {
			if largest[i].size == largest[j].size {
				return largest[i].Path < largest[j].Path
			}
			return largest[i].size > largest[j].size
		})
		if len(largest) > 5 {
			largest = largest[:5]
		}
		if size > 1<<63-1-total {
			err = sizeError("expanded bytes", 1<<63-1, l.MaxExpanded, largest)
			break
		}
		total += size
		if len(entries) < l.MaxEntries {
			entries = append(entries, entry)
			ids = append(ids, fields[2])
		}

	}
	if err == nil {
		err = scan.Err()
	}
	if err != nil {
		cancel()
	}
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	if err != nil {
		return nil, nil, err
	}
	if waitErr != nil {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, fmt.Errorf("skill git tree inspection failed")
	}
	if count > int64(l.MaxEntries) {
		return nil, nil, sizeError("entries", count, int64(l.MaxEntries), largest)
	}
	if total > l.MaxExpanded {
		return nil, nil, sizeError("expanded bytes", total, l.MaxExpanded, largest)
	}
	if err = validateNames(entries); err != nil {
		return nil, nil, err
	}
	for _, e := range entries {
		if e.Mode != 0100644 && e.Mode != 0100755 && e.Mode != 0120000 {
			return nil, nil, fmt.Errorf("invalid skill mode")
		}
	}
	return entries, ids, nil
}
func nulRecords(data []byte, atEOF bool) (int, []byte, error) {
	if i := strings.IndexByte(string(data), 0); i >= 0 {
		return i + 1, data[:i], nil
	}
	if atEOF && len(data) > 0 {
		return 0, nil, io.ErrUnexpectedEOF
	}
	return 0, nil, nil
}
func fetchBlobs(ctx context.Context, dir string, env []string, entries []Entry, ids []string) error {
	cmdCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := gitCommand(cmdCtx, dir, env, "cat-file", "--batch")
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err = cmd.Start(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("skill git blob read failed")
	}
	read := bufio.NewReader(out)
	for i, e := range entries {
		if _, err = io.WriteString(in, ids[i]+"\n"); err != nil {
			break
		}
		var line string
		line, err = read.ReadString('\n')
		if err != nil {
			break
		}
		if line != fmt.Sprintf("%s blob %d\n", ids[i], e.size) {
			err = ErrVerification
			break
		}
		var f *os.File
		f, err = os.OpenFile(e.file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			break
		}
		_, err = io.CopyN(f, read, e.size)
		closeErr := f.Close()
		if err == nil {
			err = closeErr
		}
		if err != nil {
			break
		}
		var end byte
		end, err = read.ReadByte()
		if err != nil {
			break
		}
		if end != '\n' {
			err = ErrVerification
			break
		}
	}
	in.Close()
	if err != nil {
		cancel()
	}
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return fmt.Errorf("skill git blob read failed: %w", err)
	}
	if waitErr != nil {
		return fmt.Errorf("skill git blob read failed")
	}
	return nil
}

func ValidateSource(raw, tokenEnv string) error {
	_, err := sourceURL(raw, tokenEnv)
	return err
}

func ValidSubtree(subtree string) bool {
	return subtree == "" || subtree == "." || validPath(subtree)
}

func ValidatePin(source, subtree, commit, digest string) error {
	if _, err := sourceURL(source, ""); err != nil {
		return err
	}
	if !ValidSubtree(subtree) {
		return ErrPath
	}
	if !ValidCommit(commit) {
		return fmt.Errorf("skill commit must be a full 40-character SHA")
	}
	if !ValidDigest(digest) {
		return ErrVerification
	}
	return nil
}
