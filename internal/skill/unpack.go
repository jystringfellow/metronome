package skill

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

type expandedReader struct {
	r        io.Reader
	n, limit int64
	exceeded bool
}

func (r *expandedReader) Read(p []byte) (int, error) {
	if r.exceeded {
		return 0, sizeError("archive expanded stream", r.n, r.limit, nil)
	}
	remaining := r.limit - r.n
	if remaining < 0 {
		return 0, sizeError("archive expanded stream", r.n, r.limit, nil)
	}
	// Probe at most one byte beyond the budget, without computing MaxInt64+1.
	if int64(len(p))-1 > remaining {
		p = p[:remaining+1]
	}
	n, err := r.r.Read(p)
	if int64(n) > remaining {
		actual := r.limit
		if actual < 1<<63-1 {
			actual++
		}
		// Saturate an unrepresentable observed count and keep future reads failed.
		r.n = actual
		r.exceeded = true
		return n, sizeError("archive expanded stream", actual, r.limit, nil)
	}
	r.n += int64(n)
	return n, err
}
func readArchive(input io.Reader, limits Limits) ([]Entry, func(), error) {
	noop := func() {}
	l, err := limits.normalized()
	if err != nil {
		return nil, noop, err
	}
	raw, err := io.ReadAll(io.LimitReader(input, l.MaxBytes+1))
	if err != nil {
		return nil, noop, err
	}
	if int64(len(raw)) > l.MaxBytes {
		return nil, noop, sizeError("compressed bytes", int64(len(raw)), l.MaxBytes, nil)
	}
	source := bytes.NewReader(raw)
	gz, err := gzip.NewReader(source)
	if err != nil {
		return nil, noop, err
	}
	defer gz.Close()
	gz.Multistream(false)
	// Bound framing and extended-header bytes too, before archive/tar can allocate
	// or discard them. Budget is payload plus 16 KiB framing per allowed entry.
	overhead := int64(l.MaxEntries)*16384 + 1024
	if overhead < 0 || l.MaxExpanded > 1<<63-1-overhead {
		return nil, noop, fmt.Errorf("invalid expanded budget")
	}
	expanded := &expandedReader{r: gz, limit: l.MaxExpanded + overhead}
	tr := tar.NewReader(expanded)
	dir, err := os.MkdirTemp("", "metronome-skill-verify-")
	if err != nil {
		return nil, noop, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	fail := func(err error) ([]Entry, func(), error) { cleanup(); return nil, noop, err }
	var entries []Entry
	var total int64
	var names nameValidator
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fail(err)
		}
		if len(entries) >= l.MaxEntries {
			return fail(sizeError("entries", int64(len(entries)+1), int64(l.MaxEntries), entries))
		}
		e := Entry{Path: h.Name}
		switch h.Typeflag {
		case tar.TypeReg, tar.TypeRegA:
			if h.Mode != 0644 && h.Mode != 0755 {
				return fail(fmt.Errorf("unsafe archive mode"))
			}
			e.Mode = 0100000 | uint32(h.Mode)
			e.size = h.Size
		case tar.TypeSymlink:
			if h.Mode != 0777 || h.Size != 0 {
				return fail(fmt.Errorf("unsafe symlink mode"))
			}
			e.Mode = 0120000
			e.Data = []byte(h.Linkname)
			e.size = int64(len(e.Data))
		default:
			return fail(fmt.Errorf("forbidden archive entry type %d", h.Typeflag))
		}
		if e.size < 0 || e.size > 1<<63-1-total {
			return fail(sizeError("expanded bytes", 1<<63-1, l.MaxExpanded, entries))
		}
		total += e.size
		if total > l.MaxExpanded {
			return fail(sizeError("expanded bytes", total, l.MaxExpanded, append(entries, e)))
		}
		entries = append(entries, e)
		if err := names.add(e.Path); err != nil {
			return fail(err)
		}
		if e.Mode != 0120000 {
			f, err := os.CreateTemp(dir, "blob-")
			if err != nil {
				return fail(err)
			}
			entries[len(entries)-1].file = f.Name()
			n, err := io.Copy(f, tr)
			closeErr := f.Close()
			if err != nil {
				return fail(err)
			}
			if closeErr != nil {
				return fail(closeErr)
			}
			if n != h.Size {
				return fail(ErrVerification)
			}
		}
	}
	// Reaching tar EOF alone does not verify gzip's checksum, nor rule out hidden
	// data after tar's end marker or a second gzip member.
	tail := make([]byte, 1)
	n, err := expanded.Read(tail)
	if err != io.EOF || n != 0 {
		if err == nil {
			err = fmt.Errorf("trailing archive data")
		}
		return fail(err)
	}
	if source.Len() != 0 {
		return fail(fmt.Errorf("trailing compressed data"))
	}
	if err := validate(entries); err != nil {
		return fail(err)
	}
	return entries, cleanup, nil
}

// Unpack verifies into private spools before publishing a new destination. The
// destination must not exist. os.Root confines all writes even if parents race.
func Unpack(input io.Reader, expectedDigest, expectedArchiveHash, destination string, limits Limits) error {
	l, err := limits.normalized()
	if err != nil {
		return err
	}
	raw, err := io.ReadAll(io.LimitReader(input, l.MaxBytes+1))
	if err != nil {
		return err
	}
	if int64(len(raw)) > l.MaxBytes {
		return sizeError("compressed bytes", int64(len(raw)), l.MaxBytes, nil)
	}
	if expectedArchiveHash != "" && Hash(raw) != expectedArchiveHash {
		return ErrVerification
	}
	entries, cleanup, err := readArchive(bufio.NewReader(bytes.NewReader(raw)), l)
	if err != nil {
		return err
	}
	defer cleanup()
	d, err := digest(entries)
	if err != nil {
		return err
	}
	if !ValidDigest(expectedDigest) || d != expectedDigest {
		return ErrVerification
	}
	parent, err := openDestinationParent(filepath.Dir(destination))
	if err != nil {
		return err
	}
	defer parent.Close()
	base := filepath.Base(destination)
	if !validPath(base) {
		return ErrPath
	}
	if _, err := parent.Lstat(base); !os.IsNotExist(err) {
		return fmt.Errorf("skill destination exists or cannot be inspected")
	}
	stage := ".skill-" + rand.Text()
	if err := parent.Mkdir(stage, 0700); err != nil {
		return err
	}
	defer parent.RemoveAll(stage)
	root, err := parent.OpenRoot(stage)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, e := range entries {
		if err := root.MkdirAll(path.Dir(e.Path), 0700); err != nil {
			return err
		}
		if e.Mode == 0120000 {
			continue
		}
		f, err := root.OpenFile(e.Path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, os.FileMode(e.Mode&0777))
		if err != nil {
			return err
		}
		r, err := e.open()
		if err != nil {
			f.Close()
			return err
		}
		_, err = io.Copy(f, r)
		r.Close()
		closeErr := f.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
	}
	for _, e := range entries {
		if e.Mode == 0120000 {
			target, err := linkTarget(e)
			if err != nil {
				return err
			}
			if err = root.Symlink(target, e.Path); err != nil {
				return err
			}
		}
	}
	if _, err := parent.Lstat(base); !os.IsNotExist(err) {
		return fmt.Errorf("skill destination appeared during unpack")
	}
	// Windows cannot rename the stage while its directory handle is open.
	if err := root.Close(); err != nil {
		return err
	}
	return parent.Rename(stage, base)
}

// Pin every existing parent component before using it, refusing symlinks and
// checking the opened directory identity. Later renames cannot redirect writes
// through a replacement path. No writes occur during this traversal.
func openDestinationParent(name string) (*os.Root, error) {
	absolute, err := filepath.Abs(name)
	if err != nil {
		return nil, err
	}
	anchor := filepath.VolumeName(absolute) + string(filepath.Separator)
	root, err := os.OpenRoot(anchor)
	if err != nil {
		return nil, err
	}
	rest := strings.TrimPrefix(absolute, anchor)
	for _, component := range strings.Split(rest, string(filepath.Separator)) {
		if component == "" {
			continue
		}
		info, err := root.Lstat(component)
		if err != nil {
			root.Close()
			return nil, err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			root.Close()
			return nil, ErrPath
		}
		next, err := root.OpenRoot(component)
		if err != nil {
			root.Close()
			return nil, err
		}
		actual, err := next.Stat(".")
		root.Close()
		if err != nil {
			next.Close()
			return nil, err
		}
		if !os.SameFile(info, actual) {
			next.Close()
			return nil, ErrPath
		}
		root = next
	}
	return root, nil
}
