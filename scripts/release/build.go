package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const stampPrefix = "-X github.com/jystringfellow/metronome/internal/buildinfo."

// archiveTime keeps archives reproducible; zip cannot represent dates before 1980.
var archiveTime = time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC)

func git(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %v: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(string(out)), nil
}

func build(ctx context.Context, version, outDir, pkg string, log io.Writer) error {
	if err := checkVersion(version); err != nil {
		return err
	}
	if entries, err := os.ReadDir(outDir); err == nil && len(entries) > 0 {
		return fmt.Errorf("output directory %s is not empty", outDir)
	}
	commit, err := git(ctx, ".", "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	status, err := git(ctx, ".", "status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return err
	}
	modified := fmt.Sprint(status != "")
	ldflags := "-s -w " + stampPrefix + "version=" + version + " " + stampPrefix + "commit=" + commit + " " + stampPrefix + "modified=" + modified
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}
	work, err := os.MkdirTemp("", "metronome-release-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	extras := map[string][]byte{}
	for _, name := range []string{"LICENSE", "README.md"} {
		if extras[name], err = os.ReadFile(name); err != nil {
			return err
		}
	}
	sums := map[string]string{}
	for _, t := range targets {
		bin := filepath.Join(work, t.goos+"_"+t.goarch, t.binary())
		cmd := exec.CommandContext(ctx, "go", "build", "-trimpath", "-ldflags", ldflags, "-o", bin, pkg)
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS="+t.goos, "GOARCH="+t.goarch)
		cmd.Stdout, cmd.Stderr = log, log
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("build %s/%s: %w", t.goos, t.goarch, err)
		}
		program, err := os.ReadFile(bin)
		if err != nil {
			return err
		}
		files := []archiveFile{{t.binary(), program, 0o755}, {"LICENSE", extras["LICENSE"], 0o644}, {"README.md", extras["README.md"], 0o644}}
		name := t.archive(version)
		path := filepath.Join(outDir, name)
		if t.goos == "windows" {
			err = writeZip(path, files)
		} else {
			err = writeTarGz(path, files)
		}
		if err != nil {
			return err
		}
		if sums[name], err = fileSHA256(path); err != nil {
			return err
		}
		fmt.Fprintf(log, "built %s\n", name)
	}
	if err := os.WriteFile(filepath.Join(outDir, checksumsFile), formatChecksums(sums), 0o644); err != nil {
		return err
	}
	verified, err := verifyRelease(outDir)
	if err != nil {
		return err
	}
	return requireTargets(version, verified)
}

type archiveFile struct {
	name string
	data []byte
	mode int64
}

func writeTarGz(path string, files []archiveFile) error {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, f := range files {
		header := &tar.Header{Name: f.name, Mode: f.mode, Size: int64(len(f.data)), ModTime: archiveTime, Typeflag: tar.TypeReg, Format: tar.FormatPAX}
		if err := tw.WriteHeader(header); err != nil {
			return err
		}
		if _, err := tw.Write(f.data); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	if err := gz.Close(); err != nil {
		return err
	}
	return os.WriteFile(path, buf.Bytes(), 0o644)
}

func writeZip(path string, files []archiveFile) error {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, f := range files {
		header := &zip.FileHeader{Name: f.name, Method: zip.Deflate, Modified: archiveTime}
		header.SetMode(os.FileMode(f.mode))
		w, err := zw.CreateHeader(header)
		if err != nil {
			return err
		}
		if _, err := w.Write(f.data); err != nil {
			return err
		}
	}
	if err := zw.Close(); err != nil {
		return err
	}
	return os.WriteFile(path, buf.Bytes(), 0o644)
}
