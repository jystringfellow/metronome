//go:build unix

package cli

import "os"

func restrictToOwner(string) error { return nil }

func ownerOnly(_ *os.File, info os.FileInfo) (bool, error) {
	return info.Mode().Perm()&0077 == 0, nil
}
