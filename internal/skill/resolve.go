package skill

import (
	"context"
	"fmt"
	"os"
	"strings"
	"unicode"
)

const DefaultDiffLimit int64 = 1 << 20

// ValidRef accepts a full commit SHA or a branch, tag or HEAD name Git can fetch as a single refspec source.
func ValidRef(ref string) bool {
	if ValidCommit(ref) {
		return true
	}
	if ref == "" || len(ref) > 255 || strings.HasPrefix(ref, "-") || strings.HasPrefix(ref, "/") || strings.HasSuffix(ref, "/") ||
		strings.HasSuffix(ref, ".") || strings.HasSuffix(ref, ".lock") || strings.Contains(ref, "..") || strings.Contains(ref, "@{") ||
		strings.Contains(ref, "//") || ref == "@" {
		return false
	}
	return strings.IndexFunc(ref, func(r rune) bool {
		return unicode.IsControl(r) || unicode.IsSpace(r) || strings.ContainsRune("~^:?*[\\", r) || r > unicode.MaxASCII
	}) < 0
}

func gitStart(ctx context.Context, opts FetchOptions) (context.Context, context.CancelFunc, string, []string, error) {
	scheme, err := sourceURL(opts.URL, opts.TokenEnv)
	if err != nil {
		return nil, nil, "", nil, err
	}
	timeout := opts.Timeout
	if timeout == 0 {
		timeout = DefaultFetchTimeout
	}
	if timeout < 0 {
		return nil, nil, "", nil, fmt.Errorf("invalid fetch timeout")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	dir, env, err := gitSession(ctx, opts, scheme)
	if err != nil {
		cancel()
		return nil, nil, "", nil, err
	}
	return ctx, func() { cancel(); os.RemoveAll(dir) }, dir, env, nil
}

// ResolveRef returns the full commit SHA that ref names at the source.
func ResolveRef(ctx context.Context, opts FetchOptions, ref string) (string, error) {
	if !ValidRef(ref) {
		return "", fmt.Errorf("invalid skill ref")
	}
	if ValidCommit(ref) {
		return strings.ToLower(ref), nil
	}
	ctx, done, dir, env, err := gitStart(ctx, opts)
	if err != nil {
		return "", err
	}
	defer done()
	if err = gitRun(ctx, dir, env, "fetch", "--no-tags", "--depth=1", "--", opts.URL, ref); err != nil {
		return "", fmt.Errorf("skill ref could not be fetched: %w", err)
	}
	commit, err := gitOutput(ctx, dir, env, "rev-parse", "--verify", "FETCH_HEAD^{commit}")
	if err != nil {
		return "", err
	}
	if !ValidCommit(commit) {
		return "", ErrVerification
	}
	return strings.ToLower(commit), nil
}

// Diff fetches both commits and returns Git's stat and patch for the subtree, capped at limit bytes.
func Diff(ctx context.Context, opts FetchOptions, oldCommit, newCommit string, limit int64) (string, bool, error) {
	if !ValidCommit(oldCommit) || !ValidCommit(newCommit) {
		return "", false, fmt.Errorf("skill commit must be a full 40-character SHA")
	}
	if opts.Path != "" && opts.Path != "." && !validPath(opts.Path) {
		return "", false, ErrPath
	}
	if limit <= 0 {
		limit = DefaultDiffLimit
	}
	ctx, done, dir, env, err := gitStart(ctx, opts)
	if err != nil {
		return "", false, err
	}
	defer done()
	if err = gitRun(ctx, dir, env, "fetch", "--no-tags", "--depth=1", "--", opts.URL, oldCommit, newCommit); err != nil {
		return "", false, fmt.Errorf("skill commits could not be fetched: %w", err)
	}
	args := []string{"diff", "--no-color", "--no-ext-diff", "--no-textconv", "--stat", "--patch", oldCommit, newCommit}
	if opts.Path != "" && opts.Path != "." {
		args = append(args, "--", ":(literal)"+opts.Path)
	}
	cmd := gitCommand(ctx, dir, env, args...)
	sink := &archiveSink{limit: limit}
	cmd.Stdout = sink
	if err = cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", false, ctx.Err()
		}
		return "", false, fmt.Errorf("skill diff failed")
	}
	return sink.String(), sink.count > limit, nil
}
