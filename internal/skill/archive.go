package skill

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"sort"
	"time"
)

type archiveSink struct {
	bytes.Buffer
	count, limit int64
}

func (w *archiveSink) Write(p []byte) (int, error) {
	w.count += int64(len(p))
	if w.count <= w.limit {
		_, _ = w.Buffer.Write(p)
	}
	return len(p), nil
}

// Build returns no blob on refusal, including overflow during gzip.Close.
func Build(entries []Entry, limits Limits) (Blob, error) {
	l, err := limits.normalized()
	if err != nil {
		return Blob{}, err
	}
	if err = bounds(entries, l); err != nil {
		return Blob{}, err
	}
	if err = validate(entries); err != nil {
		return Blob{}, err
	}
	d, err := digest(entries)
	if err != nil {
		return Blob{}, err
	}
	scripts, warnings, err := inspect(entries)
	if err != nil {
		return Blob{}, err
	}
	entries = append([]Entry(nil), entries...)
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	sink := &archiveSink{limit: l.MaxBytes}
	gz := gzip.NewWriter(sink)
	gz.Header.ModTime = time.Time{}
	gz.Header.OS = 255
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		h := &tar.Header{Name: e.Path, Mode: 0644, Size: e.length(), Typeflag: tar.TypeReg, Format: tar.FormatPAX}
		if e.Mode == 0100755 {
			h.Mode = 0755
		}
		if e.Mode == 0120000 {
			h.Typeflag = tar.TypeSymlink
			h.Mode = 0777
			h.Size = 0
			h.Linkname, err = linkTarget(e)
			if err != nil {
				return Blob{}, err
			}
		}
		if err = tw.WriteHeader(h); err != nil {
			return Blob{}, err
		}
		if h.Typeflag == tar.TypeReg {
			r, eErr := e.open()
			if eErr != nil {
				return Blob{}, eErr
			}
			n, eErr := io.Copy(tw, r)
			r.Close()
			if eErr != nil {
				return Blob{}, eErr
			}
			if n != e.length() {
				return Blob{}, ErrVerification
			}
		}
	}
	if err = tw.Close(); err != nil {
		return Blob{}, err
	}
	if err = gz.Close(); err != nil {
		return Blob{}, err
	}
	if sink.count > l.MaxBytes {
		return Blob{}, sizeError("compressed bytes", sink.count, l.MaxBytes, entries)
	}
	archive := sink.Bytes()
	return Blob{Digest: d, Archive: archive, ArchiveSHA256: Hash(archive), Size: int64(len(archive)), ScriptBearing: len(scripts) > 0, Scripts: scripts, Warnings: warnings}, nil
}

// Verify checks bytes and all derived metadata; archive hashes use the same
// sha256:hex notation as canonical digests, but hash the compressed bytes.
func Verify(b Blob, limits Limits) error {
	if !ValidDigest(b.Digest) || b.Size != int64(len(b.Archive)) || Hash(b.Archive) != b.ArchiveSHA256 {
		return ErrVerification
	}
	entries, cleanup, err := readArchive(bytes.NewReader(b.Archive), limits)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrVerification, err)
	}
	defer cleanup()
	d, err := digest(entries)
	if err != nil {
		return err
	}
	scripts, _, err := inspect(entries)
	if err != nil {
		return err
	}
	if d != b.Digest || b.ScriptBearing != (len(scripts) > 0) {
		return ErrVerification
	}
	return nil
}
