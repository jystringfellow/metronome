package skill

import (
	"bytes"
	"fmt"
	"io"
	"path"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

func validPath(p string) bool {
	if p == "" || len(p) > 4096 || !utf8.ValidString(p) || strings.ContainsAny(p, "\\\x00:") || strings.HasPrefix(p, "/") {
		return false
	}
	for _, c := range strings.Split(p, "/") {
		if c == "" || len(c) > 255 || c == "." || c == ".." || strings.HasSuffix(c, ".") || strings.HasSuffix(c, " ") {
			return false
		}
	}
	return true
}
func fold(p string) string { return norm.NFC.String(cases.Fold().String(norm.NFC.String(p))) }

type nameValidator struct {
	names           map[string]string
	leaves, parents map[string]bool
}

func (v *nameValidator) add(p string) error {
	if !validPath(p) {
		return fmt.Errorf("%w: %q", ErrPath, p)
	}
	if v.names == nil {
		v.names = map[string]string{}
		v.leaves = map[string]bool{}
		v.parents = map[string]bool{}
	}
	if v.leaves[p] || v.parents[p] {
		return fmt.Errorf("%w: duplicate or file/parent conflict %q", ErrPath, p)
	}
	parts := strings.Split(p, "/")
	for i := range parts {
		prefix := strings.Join(parts[:i+1], "/")
		key := fold(prefix)
		if old, ok := v.names[key]; ok && old != prefix {
			return fmt.Errorf("%w: collision %q and %q", ErrPath, old, prefix)
		}
		v.names[key] = prefix
		if i < len(parts)-1 {
			if v.leaves[prefix] {
				return fmt.Errorf("%w: file or symlink parent %q", ErrPath, prefix)
			}
			v.parents[prefix] = true
		}
	}
	v.leaves[p] = true
	return nil
}
func validateNames(entries []Entry) error {
	var names nameValidator
	for _, e := range entries {
		if err := names.add(e.Path); err != nil {
			return err
		}
	}
	return nil
}
func linkTarget(e Entry) (string, error) {
	if e.length() > 4096 {
		return "", ErrSymlink
	}
	r, err := e.open()
	if err != nil {
		return "", err
	}
	defer r.Close()
	b, err := io.ReadAll(io.LimitReader(r, 4097))
	if err != nil {
		return "", err
	}
	s := string(b)
	if s == "" || !utf8.ValidString(s) || strings.ContainsAny(s, "\\\x00:") || strings.HasPrefix(s, "/") {
		return "", ErrSymlink
	}
	for _, component := range strings.Split(s, "/") {
		if component != "." && component != ".." && (strings.HasSuffix(component, ".") || strings.HasSuffix(component, " ")) {
			return "", ErrSymlink
		}
	}
	return s, nil
}
func validate(entries []Entry) error {
	if err := validateNames(entries); err != nil {
		return err
	}
	links := map[string]string{}
	for _, e := range entries {
		switch e.Mode {
		case 0100644, 0100755:
		case 0120000:
			target, err := linkTarget(e)
			if err != nil {
				return fmt.Errorf("%w: %q", ErrSymlink, e.Path)
			}
			links[e.Path] = target
		case 0160000:
			return fmt.Errorf("%w: %q", ErrSubmodule, e.Path)
		default:
			return fmt.Errorf("invalid skill mode %o for %q", e.Mode, e.Path)
		}
		if e.Mode != 0120000 {
			r, err := e.open()
			if err != nil {
				return err
			}
			b := make([]byte, 128)
			n, readErr := r.Read(b)
			r.Close()
			if readErr != nil && readErr != io.EOF {
				return readErr
			}
			if bytes.HasPrefix(b[:n], []byte("version https://git-lfs.github.com/spec/v1")) {
				return fmt.Errorf("%w: %q", ErrLFS, e.Path)
			}
		}
	}
	foldedLinks := map[string]string{}
	for name, target := range links {
		foldedLinks[fold(name)] = target
	}
	for name, target := range links {
		pending := strings.Split(path.Join(path.Dir(name), "."), "/")
		if len(pending) == 1 && pending[0] == "." {
			pending = nil
		}
		pending = append(pending, strings.Split(target, "/")...)
		var stack []string
		steps := 0
		for len(pending) > 0 {
			c := pending[0]
			pending = pending[1:]
			switch c {
			case "", ".":
				continue
			case "..":
				if len(stack) == 0 {
					return fmt.Errorf("%w: %q", ErrSymlink, name)
				}
				stack = stack[:len(stack)-1]
				continue
			}
			stack = append(stack, c)
			if next, ok := foldedLinks[fold(strings.Join(stack, "/"))]; ok {
				steps++
				if steps > 40 {
					return fmt.Errorf("%w: %q", ErrSymlink, name)
				}
				stack = stack[:len(stack)-1]
				pending = append(strings.Split(next, "/"), pending...)
			}
		}
	}
	return nil
}
