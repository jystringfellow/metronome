package skill

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"sort"
)

func newBytesReader(b []byte) *bytes.Reader { return bytes.NewReader(b) }

// Digest hashes sorted, length-prefixed path/mode/length/content records. Modes
// are Git modes, not operating-system FileMode values.
func Digest(entries []Entry) (string, error) {
	if err := validate(entries); err != nil {
		return "", err
	}
	return digest(entries)
}
func digest(entries []Entry) (string, error) {
	entries = append([]Entry(nil), entries...)
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	h := sha256.New()
	for _, e := range entries {
		n := e.length()
		if n < 0 || uint64(n) > ^uint64(0)-uint64(len(e.Path))-20 {
			return "", fmt.Errorf("record overflow")
		}
		_ = binary.Write(h, binary.BigEndian, uint64(20+len(e.Path))+uint64(n))
		_ = binary.Write(h, binary.BigEndian, uint64(len(e.Path)))
		_, _ = io.WriteString(h, e.Path)
		_ = binary.Write(h, binary.BigEndian, e.Mode)
		_ = binary.Write(h, binary.BigEndian, uint64(n))
		r, err := e.open()
		if err != nil {
			return "", err
		}
		count, err := io.Copy(h, r)
		closeErr := r.Close()
		if err != nil {
			return "", err
		}
		if closeErr != nil {
			return "", closeErr
		}
		if count != n {
			return "", ErrVerification
		}
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}
