package main

import (
	"os"
	"testing"
)

func oversizedReceiverPrefill(_ *testing.T, _ *os.File, _ int) int {
	return 4096
}
