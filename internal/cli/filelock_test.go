package cli

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTryLockFileRefusesASecondHandleUntilTheFirstCloses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "credentials.lock")
	open := func() *os.File {
		t.Helper()
		file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			t.Fatal(err)
		}
		return file
	}
	first, second := open(), open()
	defer second.Close()

	if locked, err := tryLockFile(first); err != nil || !locked {
		t.Fatalf("first lock = %v, %v; want true, nil", locked, err)
	}
	if locked, err := tryLockFile(second); err != nil || locked {
		t.Fatalf("second lock while held = %v, %v; want false, nil", locked, err)
	}
	first.Close()
	if locked, err := tryLockFile(second); err != nil || !locked {
		t.Fatalf("second lock after release = %v, %v; want true, nil", locked, err)
	}
}
