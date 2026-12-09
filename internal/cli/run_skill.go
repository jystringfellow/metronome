package cli

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/skill"
)

// WalkDir never follows symlinks. Restore directory permissions before descending
// during cleanup; read-only delivery preserves executable bits on regular files.
func skillTreeMode(path string, readonly bool) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return err
	}
	defer root.Close()
	actual, err := root.Stat(".")
	if err != nil {
		return err
	}
	if !os.SameFile(info, actual) {
		return errors.New("skill directory changed")
	}
	return fs.WalkDir(root.FS(), ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		mode := info.Mode().Perm()
		if readonly {
			mode &^= 0222
		} else {
			mode |= 0200
			if entry.IsDir() {
				mode |= 0700
			}
		}
		return root.Chmod(path, mode)
	})
}

var errSkillDelivery = errors.New("skill delivery failed")

func (a *app) prepareSkill(ctx context.Context, b brief, options runOptions, dir string) ([]string, error) {
	pin := b.Claim.SkillPin
	if pin == nil {
		return nil, nil
	}
	if !skill.ValidDigest(pin.Digest) {
		return nil, errors.New("invalid skill digest")
	}
	env := []string{"METRONOME_SKILL_REF=" + flow.SkillRef(*pin)}
	// Recovered remote tasks already received their skill during submission. Their
	// run token and temporary delivery directory deliberately do not survive restart.
	if b.resumed {
		return env, nil
	}
	if b.runToken == "" {
		return nil, errors.New("skill delivery requires a run token")
	}
	limits, err := skill.ResolveLimits(a.skillLimits)
	if err != nil {
		return nil, errors.New("invalid skill limits")
	}
	cacheRoot, err := os.UserCacheDir()
	if err != nil {
		return nil, errors.New("skill cache unavailable")
	}
	cacheRoot, err = filepath.Abs(filepath.Join(cacheRoot, "metronome", "skills"))
	if err != nil {
		return nil, errors.New("skill cache unavailable")
	}
	if err := os.MkdirAll(cacheRoot, 0700); err != nil {
		return nil, errors.New("skill cache unavailable")
	}
	if err := os.Chmod(cacheRoot, 0700); err != nil {
		return nil, errors.New("skill cache unavailable")
	}
	cache := filepath.Join(cacheRoot, strings.TrimPrefix(pin.Digest, "sha256:")+".tar.gz")
	destination := filepath.Join(dir, "skill")
	unpack := func(path string) (fs.FileInfo, error) {
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil {
			return nil, err
		}
		return info, skill.Unpack(f, pin.Digest, "", destination, limits)
	}
	// Every hit validates the content digest through the same unpacker used on
	// downloads. Each run gets a new extraction, never a shared mutable tree.
	if opened, err := unpack(cache); err != nil {
		discardSkillCache(cache, opened)
		tmp, err := os.CreateTemp(cacheRoot, ".download-")
		if err != nil {
			return nil, errors.New("skill cache unavailable")
		}
		defer os.Remove(tmp.Name())
		defer tmp.Close()
		client := *a.client
		client.ExplicitActor = false
		client.Token = func(context.Context) (string, error) { return b.runToken, nil }
		err = client.Download(ctx, "/v1/runs/"+escapePathSegment(b.Claim.RunID)+"/skill", tmp, limits.MaxBytes)
		if err == nil {
			err = tmp.Sync()
		}
		closeErr := tmp.Close()
		if err == nil {
			err = closeErr
		}
		if err == nil {
			_, err = unpack(tmp.Name())
		}
		if err == nil {
			err = os.Rename(tmp.Name(), cache)
		}
		if err != nil {
			return nil, errors.New("skill download or verification failed")
		}
	}
	if err := skillTreeMode(destination, true); err != nil {
		return nil, errors.New("skill read-only delivery failed")
	}
	env = append(env, "METRONOME_SKILL_DIR="+destination)
	if options.remote {
		env = append(env, "METRONOME_SKILL_ARCHIVE="+cache)
	}
	return env, nil
}

// A miss observed before another runner publishes is not a file to discard.
// Likewise, a repaired archive must survive a stale reader's verification failure.
func discardSkillCache(path string, opened fs.FileInfo) {
	if opened == nil {
		return
	}
	if current, err := os.Stat(path); err == nil && os.SameFile(opened, current) {
		_ = os.Remove(path)
	}
}

func (a *app) releaseSkillFailure(ctx context.Context, b brief) error {
	if b.runToken == "" {
		return errors.New("cannot report skill failure without run token")
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeAttemptTimeout)
	defer cancel()
	client := *a.client
	client.ExplicitActor = false
	client.Token = func(context.Context) (string, error) { return b.runToken, nil }
	// Diagnostics are fixed text: source, archive and filesystem errors may contain
	// untrusted names or credentials and must not become event data.
	if err := client.Post(ctx, "/v1/runs/"+escapePathSegment(b.Claim.RunID)+"/release", "", map[string]string{"skill_fetch_error": "runner skill delivery failed"}, nil); err != nil {
		return errors.New("skill failure release failed")
	}
	return nil
}
