package main

import (
	"context"
	"os"

	"github.com/jystringfellow/metronome/internal/cli"
)

func main() {
	os.Exit(cli.Main(context.Background(), os.Args, os.Stdout, os.Stderr))
}
