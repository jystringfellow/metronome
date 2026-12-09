package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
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

func TestReleaseImageStamped(t *testing.T) {
	contents, err := os.ReadFile("../../.github/workflows/release.yml")
	if err != nil {
		t.Fatal(err)
	}
	type step struct {
		ID   string            `yaml:"id"`
		Uses string            `yaml:"uses"`
		Run  string            `yaml:"run"`
		With map[string]string `yaml:"with"`
	}
	var workflow struct {
		Jobs map[string]struct {
			Steps []step `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(contents, &workflow); err != nil {
		t.Fatal(err)
	}
	steps := workflow.Jobs["image"].Steps
	stamps := slices.IndexFunc(steps, func(s step) bool { return s.ID == "stamps" })
	build := slices.IndexFunc(steps, func(s step) bool {
		return strings.HasPrefix(s.Uses, "docker/build-push-action@") && s.With["push"] == "true"
	})
	if stamps < 0 || build < stamps || steps[stamps].Run != `sh .github/release/stamps.sh >> "$GITHUB_OUTPUT"` {
		t.Fatalf("image job must write stamps.sh output before the published build: %+v", steps)
	}
	args := strings.Split(strings.TrimSpace(steps[build].With["build-args"]), "\n")
	for _, stamp := range []struct{ arg, output string }{
		{"VERSION", "version"}, {"COMMIT", "commit"}, {"MODIFIED", "modified"},
	} {
		if !slices.Contains(args, stamp.arg+"=${{ steps.stamps.outputs."+stamp.output+" }}") {
			t.Errorf("published image build must pass %s from stamps output %s; build-args %q", stamp.arg, stamp.output, args)
		}
	}

	for _, tool := range []string{"sh", "git"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is required: %v", tool, err)
		}
	}
	command := exec.Command("sh", ".github/release/stamps.sh")
	command.Dir = "../.."
	command.Env = append(os.Environ(), "GITHUB_REF_TYPE=tag", "GITHUB_REF_NAME=v1.4.2")
	output, err := command.Output()
	if err != nil {
		t.Fatalf("stamps.sh: %v", err)
	}
	if lines := strings.Split(strings.TrimSpace(string(output)), "\n"); len(lines) != 3 || lines[0] != "version=v1.4.2" || !strings.HasPrefix(lines[1], "commit=") || !strings.HasPrefix(lines[2], "modified=") {
		t.Fatalf("stamps.sh output for tag v1.4.2 = %q", output)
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
