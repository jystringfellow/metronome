package cli_test

import (
	"errors"
	"os"
	"testing"
)

func tryLockShared(*os.File) error { return errors.ErrUnsupported }

func tryLockExclusive(*os.File) error { return errors.ErrUnsupported }

func makeTestFifo(string) error { return errors.ErrUnsupported }

func serverStopHelper([]string) (int, error) { return 99, errors.ErrUnsupported }

func cleanupStopHelpers(*testing.T, string) {}

func processRunning(int) bool { return false }
