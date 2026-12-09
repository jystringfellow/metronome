// Command release builds the metronome CLI release assets and publishes them to a GitHub release and the
// Homebrew/Scoop tap. See docs/releasing.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
)

const usage = `usage: go run ./scripts/release COMMAND [flags]

  build -version vX.Y.Z -out DIR [-package ./cmd/metronome]
        cross-compile the CLI archives and write DIR/checksums.txt
  verify -version vX.Y.Z -dir DIR
        check that DIR holds an archive for every target and that each matches checksums.txt
  formula -version vX.Y.Z -dir DIR [-repo OWNER/NAME]
        print the Homebrew formula for the release in DIR
  scoop -version vX.Y.Z -dir DIR [-repo OWNER/NAME]
        print the Scoop manifest for the release in DIR
  github-release -version vX.Y.Z -dir DIR [-repo OWNER/NAME] [-gh gh]
        create the GitHub release for the tag and upload the archives and checksums
  publish -version vX.Y.Z -dir DIR -tap OWNER/NAME [-repo OWNER/NAME] [-remote URL]
        commit Formula/metronome.rb and bucket/metronome.json to the tap, authenticating with TAP_TOKEN
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr, os.Getenv); err != nil {
		fmt.Fprintf(os.Stderr, "release: %s\n", err)
		var usageErr usageError
		if errors.As(err, &usageErr) {
			os.Exit(2)
		}
		os.Exit(1)
	}
}

type usageError struct{ error }

func run(ctx context.Context, args []string, out, errOut io.Writer, getenv func(string) string) error {
	if len(args) == 0 {
		return usageError{errors.New("missing command\n" + usage)}
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	version := fs.String("version", "", "")
	dir := fs.String("dir", "", "")
	outDir := fs.String("out", "", "")
	pkg := fs.String("package", "./cmd/metronome", "")
	repo := fs.String("repo", "playlist-tech/metronome", "")
	gh := fs.String("gh", "gh", "")
	tap := fs.String("tap", "", "")
	remote := fs.String("remote", "", "")
	if err := fs.Parse(args[1:]); err != nil {
		return usageError{err}
	}
	if fs.NArg() != 0 {
		return usageError{fmt.Errorf("unexpected argument %q", fs.Arg(0))}
	}
	need := func(values ...*string) error {
		for _, value := range values {
			if *value == "" {
				return usageError{fmt.Errorf("%s: missing a required flag\n%s", args[0], usage)}
			}
		}
		return nil
	}
	switch args[0] {
	case "build":
		if err := need(version, outDir); err != nil {
			return err
		}
		return build(ctx, *version, *outDir, *pkg, errOut)
	case "verify":
		if err := need(version, dir); err != nil {
			return err
		}
		_, err := loadRelease(*version, *repo, *dir)
		return err
	case "formula", "scoop":
		if err := need(version, dir); err != nil {
			return err
		}
		r, err := loadRelease(*version, *repo, *dir)
		if err != nil {
			return err
		}
		var text string
		if args[0] == "formula" {
			text, err = r.formula()
		} else {
			text, err = r.scoopManifest()
		}
		if err != nil {
			return err
		}
		_, err = io.WriteString(out, text)
		return err
	case "github-release":
		if err := need(version, dir); err != nil {
			return err
		}
		r, err := loadRelease(*version, *repo, *dir)
		if err != nil {
			return err
		}
		return r.githubRelease(ctx, *gh, out, errOut)
	case "publish":
		if err := need(version, dir, tap); err != nil {
			return err
		}
		r, err := loadRelease(*version, *repo, *dir)
		if err != nil {
			return err
		}
		return r.publishTap(ctx, *tap, *remote, getenv("TAP_TOKEN"), out)
	}
	return usageError{fmt.Errorf("unknown command %q\n%s", args[0], usage)}
}
