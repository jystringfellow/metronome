package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestContainerImage(t *testing.T) {
	contents, err := os.ReadFile("../../Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	var bases []string
	final := map[string]string{}
	buildArgs := map[string]string{}
	var buildCommand string
	for _, line := range strings.Split(strings.ReplaceAll(string(contents), "\\\n", " "), "\n") {
		instruction, value, _ := strings.Cut(strings.TrimSpace(line), " ")
		if instruction == "FROM" {
			fields := strings.Fields(value)
			if strings.HasPrefix(fields[0], "--platform=") {
				fields = fields[1:]
			}
			bases = append(bases, fields[0])
			final = map[string]string{}
		}
		if len(bases) == 1 && instruction == "ARG" {
			name, setting, _ := strings.Cut(value, "=")
			buildArgs[name] = setting
		}
		if len(bases) == 1 && instruction == "RUN" && strings.Contains(value, "go build") {
			buildCommand = strings.Join(strings.Fields(value), " ")
		}
		final[instruction] = value
	}
	file := string(contents)
	checked := strings.Index(file, "sha256sum -c gh.sha256")
	downloaded := strings.Index(file, "curl -fsSLO")
	extracted := strings.Index(file, "tar -xzf")
	tests := []struct {
		name string
		ok   bool
	}{
		{"uses bundled Dockerfile frontend", !strings.Contains(file, "# syntax=")},
		{"cross-compiled static executable", strings.HasPrefix(buildCommand, `CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w `) && strings.HasSuffix(buildCommand, `" -o /out/metronome ./cmd/metronome`)},
		{"final stage runs as non-root", final["USER"] == "65532:65532"},
		{"entrypoint forwards signals to metronome", final["ENTRYPOINT"] == `["/sbin/tini", "--", "metronome"]`},
		{"server uses the data directory", final["CMD"] == `["serve", "--addr", "0.0.0.0:7340", "--db", "/data/metronome.db"]`},
		{"gh verified before extraction", downloaded >= 0 && checked > downloaded && extracted > checked},
		{"base images declared", len(bases) == 3},
	}
	for _, stamp := range []struct{ arg, field, defaultValue string }{
		{"VERSION", "version", "devel"}, {"COMMIT", "commit", ""}, {"MODIFIED", "modified", ""},
	} {
		setting, exists := buildArgs[stamp.arg]
		flag := "-X github.com/jystringfellow/metronome/internal/buildinfo." + stamp.field + "=${" + stamp.arg + "}"
		if !exists || setting != stamp.defaultValue || !strings.Contains(buildCommand, flag) {
			t.Errorf("build stage must declare and stamp %s", stamp.arg)
		}
	}
	for _, base := range bases {
		tests = append(tests, struct {
			name string
			ok   bool
		}{"versioned base " + base, strings.Contains(base, ":") && !strings.HasSuffix(base, ":latest")})
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if !test.ok {
				t.Fatal(test.name + " check failed")
			}
		})
	}
}

func TestContainerBuild(t *testing.T) {
	if os.Getenv("METRONOME_TEST_IMAGE_BUILD") != "1" {
		t.Skip("set METRONOME_TEST_IMAGE_BUILD=1 to build the native and multi-platform images")
	}
	for _, test := range []struct {
		name   string
		args   []string
		format string
	}{
		{"native", []string{"build"}, "docker"},
		{"multi-platform", []string{"buildx", "build", "--platform", "linux/amd64,linux/arm64", "--sbom=true", "--provenance=mode=max"}, "oci"},
	} {
		t.Run(test.name, func(t *testing.T) {
			archive := filepath.Join(t.TempDir(), "image.tar")
			args := append(test.args, "--progress=plain", "--output", "type="+test.format+",dest="+archive, ".")
			command := exec.Command("docker", args...)
			command.Dir = "../.."
			if output, err := command.CombinedOutput(); err != nil {
				t.Fatalf("docker build failed: %v\n%s", err, output)
			}
		})
	}
}
