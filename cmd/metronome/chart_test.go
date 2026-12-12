package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/instance"
	"gopkg.in/yaml.v3"
)

type chartContainer struct {
	StartupProbe   map[string]any `yaml:"startupProbe"`
	LivenessProbe  map[string]any `yaml:"livenessProbe"`
	ReadinessProbe map[string]any `yaml:"readinessProbe"`
	Name           string
	Args           []string
	Env            []struct {
		Name      string
		Value     string
		ValueFrom map[string]any `yaml:"valueFrom"`
	}
	EnvFrom      []map[string]any `yaml:"envFrom"`
	VolumeMounts []struct {
		Name      string
		MountPath string `yaml:"mountPath"`
		ReadOnly  bool   `yaml:"readOnly"`
	} `yaml:"volumeMounts"`
}

type chartProjection struct {
	DefaultMode int `yaml:"defaultMode"`
	Sources     []struct {
		Secret struct {
			Name  string
			Items []struct{ Key, Path string }
		}
	}
}

func chartMetronome(t *testing.T, document string) (chartContainer, *chartProjection) {
	t.Helper()
	var deployment struct {
		Spec struct {
			Template struct {
				Spec struct {
					Containers []chartContainer
					Volumes    []struct {
						Name      string
						Projected *chartProjection
					}
				}
			}
		}
	}
	if err := yaml.Unmarshal([]byte(document), &deployment); err != nil {
		t.Fatal(err)
	}
	pod := deployment.Spec.Template.Spec
	var projection *chartProjection
	for _, volume := range pod.Volumes {
		if volume.Name == "secret-files" {
			projection = volume.Projected
		}
	}
	for _, container := range pod.Containers {
		if container.Name == "metronome" {
			return container, projection
		}
	}
	t.Fatal("metronome container missing")
	return chartContainer{}, nil
}

func chartFileMode(t *testing.T, deployment string, expected map[string]string) {
	t.Helper()
	container, projection := chartMetronome(t, deployment)
	if len(container.EnvFrom) != 0 {
		t.Fatal("file mode includes envFrom")
	}
	paths := map[string]string{}
	for _, entry := range container.Env {
		if _, secretRef := entry.ValueFrom["secretKeyRef"]; secretRef {
			t.Fatal("file mode includes secretKeyRef")
		}
		switch entry.Name {
		case "GH_TOKEN", "METRONOME_DB", "EXAMPLE_BACKLOG_BEARER", "METRONOME_GITHUB_APP_PRIVATE_KEY", "METRONOME_BOARD_SESSION_KEY":
			t.Fatal("file mode includes a direct credential", entry.Name)
		}
		if name, ok := strings.CutSuffix(entry.Name, "_FILE"); ok {
			paths[name] = entry.Value
		}
	}
	if projection == nil || projection.DefaultMode != 0440 || len(projection.Sources) != len(expected) {
		t.Fatal("missing or invalid secret file projection")
	}
	mounted := false
	for _, mount := range container.VolumeMounts {
		if mount.Name == "secret-files" {
			mounted = mount.MountPath == "/run/metronome/secrets" && mount.ReadOnly
		}
	}
	if !mounted {
		t.Fatal("secret files mount missing or writable")
	}
	guard := slices.Index(container.Args, "--secret-files-only")
	db := max(slices.Index(container.Args, "--db"), slices.Index(container.Args, "--db-env"))
	if db < 0 || guard <= db+1 {
		t.Fatal("file mode guard missing or before DB args")
	}
	declared := map[string]bool{}
	for index, arg := range container.Args {
		if arg == "--secret-file" {
			if index < guard || index+1 == len(container.Args) || declared[container.Args[index+1]] {
				t.Fatal("secret declaration before guard, missing name, or duplicate")
			}
			declared[container.Args[index+1]] = true
		}
	}
	projected := map[string]string{}
	for _, source := range projection.Sources {
		for _, item := range source.Secret.Items {
			projected[item.Path] = source.Secret.Name + "/" + item.Key
		}
	}
	if !reflect.DeepEqual(projected, expected) || len(paths) != len(expected) || len(declared) != len(expected) {
		t.Fatal("projection, path environment and declarations do not match")
	}
	for name := range expected {
		if !declared[name] || paths[name] != "/run/metronome/secrets/"+name {
			t.Fatal("incorrect file declaration or path", name)
		}
	}
}

func chartExamples(t *testing.T, path, language string, count int) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	rest := string(data)
	examples := make([]string, 0, count)
	for range count {
		_, after, found := strings.Cut(rest, "```"+language+"\n")
		if !found {
			t.Fatalf("missing %s example in %s", language, path)
		}
		example, remaining, found := strings.Cut(after, "```")
		if !found {
			t.Fatalf("unterminated example in %s", path)
		}
		examples = append(examples, example)
		rest = remaining
	}
	return examples
}

func chartValues(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "values.yaml")
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func chartContains(t *testing.T, document string, fragments ...string) {
	t.Helper()
	for _, fragment := range fragments {
		if !strings.Contains(document, fragment) {
			t.Errorf("missing %q in:\n%s", fragment, document)
		}
	}
}

func chartOmits(t *testing.T, document string, fragments ...string) {
	t.Helper()
	for _, fragment := range fragments {
		if strings.Contains(document, fragment) {
			t.Errorf("unexpected %q in:\n%s", fragment, document)
		}
	}
}

func chartDocuments(t *testing.T, output string) map[string]string {
	t.Helper()
	documents := map[string]string{}
	for _, document := range strings.Split(output, "\n---\n") {
		kind := ""
		for _, line := range strings.Split(document, "\n") {
			if value, found := strings.CutPrefix(line, "kind: "); found {
				kind = value
				break
			}
		}
		if kind == "" {
			continue
		}
		if _, exists := documents[kind]; exists {
			t.Fatalf("duplicate manifest kind %s", kind)
		}
		if kind == "Secret" {
			t.Fatal("chart must reference, not create, Secrets")
		}
		documents[kind] = document
	}
	return documents
}

func chartKinds(t *testing.T, documents map[string]string, kinds ...string) {
	t.Helper()
	if len(documents) != len(kinds) {
		t.Errorf("expected %d manifests, got %d", len(kinds), len(documents))
	}
	for _, kind := range kinds {
		if documents[kind] == "" {
			t.Errorf("missing %s manifest", kind)
		}
	}
}

func chartConfig(t *testing.T, document string) string {
	t.Helper()
	_, rest, found := strings.Cut(document, "  instance.json: |\n")
	if !found {
		t.Fatalf("missing instance.json block:\n%s", document)
	}
	var lines []string
	for _, line := range strings.Split(rest, "\n") {
		if value, found := strings.CutPrefix(line, "    "); found {
			lines = append(lines, value)
		} else {
			break
		}
	}
	return strings.Join(lines, "\n")
}

func chartChecksum(t *testing.T, document string) string {
	t.Helper()
	for _, line := range strings.Split(document, "\n") {
		if value, found := strings.CutPrefix(strings.TrimSpace(line), "checksum/config: "); found {
			return value
		}
	}
	t.Fatal("missing config checksum")
	return ""
}

func TestHelmChart(t *testing.T) {
	helm, err := exec.LookPath("helm")
	if err != nil {
		if os.Getenv("METRONOME_TEST_HELM") == "1" {
			t.Fatal("METRONOME_TEST_HELM=1 requires helm on PATH")
		}
		t.Skip("helm not installed; set METRONOME_TEST_HELM=1 to require it")
	}
	const chart = "../../deploy/helm/metronome"
	examples := chartExamples(t, "../../docs/kubernetes.md", "yaml", 4)
	postgres := chartValues(t, examples[0])
	sqlite := chartValues(t, examples[1])
	proxy := chartValues(t, examples[2])
	branding := chartValues(t, examples[3])
	legacy := chartValues(t, `
image: {tag: "1.4.2"}
database:
  postgres: {existingSecret: metronome-db, key: connection}
secretEnv:
  - {name: GH_TOKEN, secretName: metronome-github, key: token}
envFromSecrets: [example-secrets]
`)
	const sentinel = "example-chart-must-not-render-secret-value"
	render := func(args ...string) (string, error) {
		output, err := exec.Command(helm, append([]string{"template", "test", chart}, args...)...).CombinedOutput()
		return string(output), err
	}
	mustRender := func(t *testing.T, args ...string) map[string]string {
		t.Helper()
		output, err := render(args...)
		if err != nil {
			t.Fatalf("helm template: %v\n%s", err, output)
		}
		if strings.Contains(output, sentinel) {
			t.Fatal("render contains a credential value")
		}
		return chartDocuments(t, output)
	}
	refuse := func(t *testing.T, expected string, args ...string) {
		t.Helper()
		output, err := render(args...)
		if err == nil || !strings.Contains(output, expected) {
			t.Fatalf("expected template error containing %q, got %v:\n%s", expected, err, output)
		}
	}

	// Baseline: main 04b201f32e6c81e7418040d6cab5ed714fdb5ffd, Helm v4.3.1.
	// Extract that revision with git archive, then save stdout of `helm template
	// test <extracted chart> -f <documented postgres/sqlite values>` verbatim.
	// Helm was built from helm.sh/helm/v4/cmd/helm@v4.3.1.
	t.Run("standby off golden", func(t *testing.T) {
		for _, test := range []struct{ name, values string }{{"postgres", postgres}, {"sqlite", sqlite}} {
			t.Run(test.name, func(t *testing.T) {
				want, err := os.ReadFile("testdata/helm-" + test.name + ".golden.yaml")
				if err != nil {
					t.Fatal(err)
				}
				for _, extra := range [][]string{nil, {"--set", "standby.enabled=false"}} {
					output, err := render(append([]string{"-f", test.values}, extra...)...)
					if err != nil || !bytes.Equal([]byte(output), want) {
						t.Fatalf("disabled render differs from pre-change golden (error %v):\n%s", err, output)
					}
					deployment := chartDocuments(t, output)["Deployment"]
					chartContains(t, deployment, "type: Recreate")
					chartOmits(t, deployment, "minReadySeconds:", "--standby")
				}
			})
		}
	})
	t.Run("standby", func(t *testing.T) {
		for _, values := range []string{postgres, legacy} {
			for _, override := range []string{"default", "file", "set"} {
				args := []string{"-f", values, "--set", "standby.enabled=true"}
				hold, minimum := "25s", 5
				if override != "default" {
					if override == "file" {
						args = append(args, "-f", chartValues(t, "standby: {hold: 40s, minReadySeconds: 12}\nterminationGracePeriodSeconds: 20\n"))
					} else {
						args = append(args, "--set", "standby.hold=40s,standby.minReadySeconds=12,terminationGracePeriodSeconds=20")
					}
					hold, minimum = "40s", 12
				}
				document := mustRender(t, args...)["Deployment"]
				var deployment struct {
					Spec struct {
						Template struct {
							Spec struct {
								TerminationGracePeriodSeconds int `yaml:"terminationGracePeriodSeconds"`
							}
						}
						Replicas        int
						MinReadySeconds int `yaml:"minReadySeconds"`
						Strategy        struct {
							Type          string
							RollingUpdate map[string]any `yaml:"rollingUpdate"`
						}
					}
				}
				if err := yaml.Unmarshal([]byte(document), &deployment); err != nil {
					t.Fatal(err)
				}
				spec := deployment.Spec
				grace := 30
				if override != "default" {
					grace = 20
				}
				if spec.Template.Spec.TerminationGracePeriodSeconds != grace {
					t.Fatalf("incorrect termination grace: %+v", spec.Template.Spec)
				}
				if spec.Replicas != 1 || spec.MinReadySeconds != minimum || spec.Strategy.Type != "RollingUpdate" ||
					!reflect.DeepEqual(spec.Strategy.RollingUpdate, map[string]any{"maxSurge": 1, "maxUnavailable": 0}) {
					t.Fatalf("incorrect standby deployment: %+v", spec)
				}
				container, _ := chartMetronome(t, document)
				base := mustRender(t, "-f", values)["Deployment"]
				original, _ := chartMetronome(t, base)
				if !reflect.DeepEqual(container.Args, append(append([]string{}, original.Args...), "--standby", "--standby-hold", hold)) {
					t.Fatalf("incorrect standby args: %v", container.Args)
				}
				// Compare complete probe mappings, including timing, to the disabled deployment.
				if !reflect.DeepEqual(container.StartupProbe, original.StartupProbe) ||
					!reflect.DeepEqual(container.LivenessProbe, original.LivenessProbe) ||
					!reflect.DeepEqual(container.ReadinessProbe, original.ReadinessProbe) {
					t.Fatal("standby changed probes")
				}
			}
		}
	})
	t.Run("standby refusals", func(t *testing.T) {
		refuse(t, "standby.enabled requires database.type=postgres", "-f", sqlite, "--set", "standby.enabled=true")
		refuse(t, "standby.enabled does not support authProxy.enabled", "-f", postgres, "-f", proxy, "--set", "standby.enabled=true")
		for _, setting := range []string{"terminationGracePeriodSeconds", "standby.minReadySeconds"} {
			invalid := []string{"0", "-1", "1.5", "invalid", "true", "null", `"20"`}
			if setting == "terminationGracePeriodSeconds" {
				invalid = append(invalid, "19", "20.5")
			}
			for _, value := range invalid {
				t.Run(setting+"/"+value, func(t *testing.T) {
					fileValue := setting + ": " + value
					if setting == "standby.minReadySeconds" {
						fileValue = "standby: {minReadySeconds: " + value + "}"
					}
					refuse(t, setting+" must be", "-f", postgres, "--set", "standby.enabled=true", "-f", chartValues(t, fileValue))
					if value != `"20"` {
						refuse(t, setting+" must be", "-f", postgres, "--set", "standby.enabled=true", "--set", setting+"="+value)
					}
				})
			}
		}
		mustRender(t, "-f", postgres, "--set", "standby.enabled=false,standby.hold=null,standby.minReadySeconds=-1,terminationGracePeriodSeconds=19")
	})

	t.Run("standby replicas", func(t *testing.T) {
		replicas := func(document string) int {
			var deployment struct{ Spec struct{ Replicas int } }
			if err := yaml.Unmarshal([]byte(document), &deployment); err != nil {
				t.Fatal(err)
			}
			return deployment.Spec.Replicas
		}
		single := mustRender(t, "-f", postgres, "--set", "standby.enabled=true")
		if replicas(single["Deployment"]) != 1 || single["PodDisruptionBudget"] != "" {
			t.Fatalf("default standby must keep one replica and no budget:\n%s", single["Deployment"])
		}
		chartOmits(t, single["Deployment"], "--advertise-url", "POD_IP")
		pair := mustRender(t, "-f", postgres, "--set", "standby.enabled=true,standby.replicas=2,standby.podDisruptionBudget.enabled=true")
		if replicas(pair["Deployment"]) != 2 {
			t.Fatalf("expected two replicas:\n%s", pair["Deployment"])
		}
		chartContains(t, pair["Deployment"], "--advertise-url", "http://$(POD_IP):7340", "fieldPath: status.podIP", "--standby")
		chartContains(t, pair["PodDisruptionBudget"], "kind: PodDisruptionBudget", "minAvailable: 1")
		noBudget := mustRender(t, "-f", postgres, "--set", "standby.enabled=true,standby.replicas=2")
		if noBudget["PodDisruptionBudget"] != "" {
			t.Fatal("the budget must be optional")
		}
		refuse(t, "standby.replicas above 1 requires standby.enabled=true", "-f", postgres, "--set", "standby.replicas=2")
		refuse(t, "standby.podDisruptionBudget.enabled requires standby.replicas of at least 2", "-f", postgres, "--set", "standby.enabled=true,standby.podDisruptionBudget.enabled=true")
		for _, value := range []string{"0", "-1", "1.5", "true", `"2"`} {
			refuse(t, "standby.replicas must be an integer of at least 1", "-f", postgres, "--set", "standby.enabled=true", "-f", chartValues(t, "standby: {replicas: "+value+"}"))
		}
	})
	t.Run("standby off rollback on two replicas", func(t *testing.T) {
		data, err := os.ReadFile("../../docs/kubernetes.md")
		if err != nil {
			t.Fatal(err)
		}
		var standbyOff string
		for _, line := range strings.Split(string(data), "\n") {
			if set, found := strings.CutPrefix(strings.TrimSpace(line), "--set standby.enabled=false,"); found {
				standbyOff = "standby.enabled=false," + set
				break
			}
		}
		if standbyOff == "" {
			t.Fatal("docs/kubernetes.md has no documented --set standby.enabled=false command")
		}
		installed := chartValues(t, "standby: {enabled: true, replicas: 2, podDisruptionBudget: {enabled: true}}")
		off := mustRender(t, "-f", postgres, "-f", installed, "--set", standbyOff)
		var deployment struct {
			Spec struct {
				Replicas int
				Strategy struct{ Type string }
			}
		}
		if err := yaml.Unmarshal([]byte(off["Deployment"]), &deployment); err != nil {
			t.Fatal(err)
		}
		if deployment.Spec.Replicas != 1 || deployment.Spec.Strategy.Type != "Recreate" || off["PodDisruptionBudget"] != "" {
			t.Fatalf("documented standby-off command must render Recreate, one replica and no budget:\n%s", off["Deployment"])
		}
		chartOmits(t, off["Deployment"], "--standby")
		refuse(t, "standby.replicas above 1 requires standby.enabled=true", "-f", postgres, "-f", installed, "--set", "standby.enabled=false")
	})
	t.Run("standby trusted pod networks", func(t *testing.T) {
		const auth = `issuer: https://issuer.example.com, audience: metronome, actor_claim: email, client_id: board, board_origin: "https://metronome.example.com"`
		board := chartValues(t, "config: {auth: {"+auth+"}}")
		proxies := func(t *testing.T, args ...string) []string {
			t.Helper()
			documents := mustRender(t, append([]string{"-f", postgres}, args...)...)
			cfg, err := instance.Parse(strings.NewReader(chartConfig(t, documents["ConfigMap"])))
			if err != nil || cfg.Auth == nil {
				t.Fatalf("rendered config does not load: %v", err)
			}
			var got []string
			for _, prefix := range cfg.Auth.TrustedProxyPrefixes() {
				got = append(got, prefix.String())
			}
			return got
		}
		pod := []string{"10.244.0.0/16", "fd00:10:244::/48"}
		podValues := chartValues(t, `standby: {podNetworks: ["10.244.0.0/16", "fd00:10:244::/48"]}`)
		refuse(t, "standby.podNetworks must be set", "-f", postgres, "-f", board, "--set", "standby.enabled=true,standby.replicas=2")
		if got := proxies(t, "-f", board, "-f", podValues, "--set", "standby.enabled=true,standby.replicas=2"); !slices.Equal(got, pod) {
			t.Fatalf("forwarding pods must trust the pod networks, got %v", got)
		}
		explicit := chartValues(t, "config: {auth: {"+auth+`, trusted_proxies: ["192.0.2.25/32", "10.244.0.0/16"]}}`)
		if got := proxies(t, "-f", explicit, "-f", podValues, "--set", "standby.enabled=true,standby.replicas=2"); !slices.Equal(got, append([]string{"192.0.2.25/32"}, pod...)) {
			t.Fatalf("explicit list must be kept and extended without duplicates, got %v", got)
		}
		narrowed := chartValues(t, `standby: {podNetworks: ["10.244.0.0/16"]}`)
		if got := proxies(t, "-f", board, "-f", narrowed, "--set", "standby.enabled=true,standby.replicas=2"); !slices.Equal(got, []string{"10.244.0.0/16"}) {
			t.Fatalf("narrowed pod networks, got %v", got)
		}
		optOut := chartValues(t, `standby: {podNetworks: []}`)
		for _, args := range [][]string{
			{"-f", board, "--set", "standby.enabled=true"},
			{"-f", board},
			{"-f", board, "-f", optOut, "--set", "standby.enabled=true,standby.replicas=2"},
		} {
			if got := proxies(t, args...); len(got) != 0 {
				t.Fatalf("%v must not trust pod networks, got %v", args, got)
			}
		}
		chartOmits(t, chartConfig(t, mustRender(t, "-f", postgres, "--set", "standby.enabled=true,standby.replicas=2")["ConfigMap"]), "trusted_proxies")
	})
	t.Run("standby spreads replicas across nodes", func(t *testing.T) {
		spread := func(t *testing.T, args ...string) string {
			t.Helper()
			var deployment struct {
				Spec struct {
					Template struct {
						Spec struct {
							TopologySpreadConstraints []map[string]any `yaml:"topologySpreadConstraints"`
						}
					}
				}
			}
			if err := yaml.Unmarshal([]byte(mustRender(t, args...)["Deployment"]), &deployment); err != nil {
				t.Fatal(err)
			}
			constraints := deployment.Spec.Template.Spec.TopologySpreadConstraints
			if len(constraints) == 0 {
				return ""
			}
			out, err := yaml.Marshal(constraints)
			if err != nil {
				t.Fatal(err)
			}
			return string(out)
		}
		standby := []string{"-f", postgres, "--set", "standby.enabled=true,standby.replicas=2"}
		got := spread(t, standby...)
		chartContains(t, got, "topologyKey: kubernetes.io/hostname", "whenUnsatisfiable: ScheduleAnyway", "maxSkew: 1", "app.kubernetes.io/name: metronome", "app.kubernetes.io/instance: test")
		if got := spread(t, "-f", postgres, "--set", "standby.enabled=true"); got != "" {
			t.Fatalf("a single replica must not render a spread:\n%s", got)
		}
		if got := spread(t, "-f", postgres); got != "" {
			t.Fatalf("standby off must not render a spread:\n%s", got)
		}
		custom := chartValues(t, "topologySpreadConstraints:\n  - {maxSkew: 2, topologyKey: topology.kubernetes.io/zone, whenUnsatisfiable: DoNotSchedule, labelSelector: {matchLabels: {app: x}}}\n")
		override := spread(t, append(slices.Clone(standby), "-f", custom)...)
		chartContains(t, override, "topology.kubernetes.io/zone", "DoNotSchedule")
		chartOmits(t, override, "kubernetes.io/hostname")
		if got := spread(t, append(slices.Clone(standby), "--set", "topologySpreadConstraints=null")...); got == "" {
			t.Fatal("null must keep the default spread")
		}
		if got := spread(t, append(slices.Clone(standby), "-f", chartValues(t, "topologySpreadConstraints: []\n"))...); got != "" {
			t.Fatalf("an empty list must disable the spread:\n%s", got)
		}
	})
	t.Run("standby advertises global pod IPs only when allowed", func(t *testing.T) {
		pair := []string{"-f", postgres, "--set", "standby.enabled=true,standby.replicas=2"}
		chartOmits(t, mustRender(t, pair...)["Deployment"], "--advertise-allow-global")
		global := append(slices.Clone(pair), "--set", "standby.advertiseAllowGlobal=true")
		refuse(t, "standby.advertiseAllowGlobal=true requires a non-empty standby.advertiseAllowGlobalCIDRs", global...)
		refuse(t, "standby.advertiseAllowGlobal=true requires a non-empty standby.advertiseAllowGlobalCIDRs", append(slices.Clone(global), "--set", "standby.advertiseAllowGlobalCIDRs=null")...)
		chartOmits(t, mustRender(t, pair...)["Deployment"], "--advertise-allow-global-cidr")
		scoped := mustRender(t, append(slices.Clone(global), "--set", "standby.advertiseAllowGlobalCIDRs={2001:db8:1::/64,203.0.113.0/24}")...)["Deployment"]
		chartContains(t, scoped, "- --advertise-allow-global\n", "- --advertise-allow-global-cidr\n", `"2001:db8:1::/64,203.0.113.0/24"`)
		refuse(t, "standby.advertiseAllowGlobalCIDRs requires standby.advertiseAllowGlobal=true", append(slices.Clone(pair), "--set", "standby.advertiseAllowGlobalCIDRs={2001:db8:1::/64}")...)
	})
	t.Run("standby hold", func(t *testing.T) {
		for _, value := range []string{"25", "0", "true", "null", `""`, `"25"`, `"bogus"`, `"1d"`, `"-25s"`, `"25s garbage"`, `"1e2s"`, `"999999999999999999999h"`, `"9223372036854775808ns"`, `"9223372036854775807ns1ns"`, `"0s"`, `".999999999s"`} {
			t.Run("invalid/"+value, func(t *testing.T) {
				refuse(t, "standby.hold must be a Go duration string of at least 1s", "-f", postgres, "--set", "standby.enabled=true", "-f", chartValues(t, "standby: {hold: "+value+"}"))
				// CLI strings need --set-string to preserve their type (not YAML quotes).
				flag, cliValue := "--set", value
				if strings.HasPrefix(value, `"`) {
					flag, cliValue = "--set-string", strings.Trim(value, `"`)
				}
				refuse(t, "standby.hold must be a Go duration string of at least 1s", "-f", postgres, "--set", "standby.enabled=true", flag, "standby.hold="+cliValue)
			})
		}
		for _, value := range []string{"1s", "22.999999999s", "23s", "23.000000001s", "25.5s", "1m30s", "+1m", "25000ms", "25000000us", "25000000µs", "25000000μs", ".5m", "25.s", "0.01h", "9223372036854775807ns", "2562047h47m16.854775807s"} {
			t.Run("duration/"+value, func(t *testing.T) {
				duration, err := time.ParseDuration(value)
				if err != nil || duration < time.Second {
					t.Fatalf("invalid duration test case: %s: %v", value, err)
				}
				for _, extra := range [][]string{
					{"-f", chartValues(t, "standby: {hold: "+value+"}")},
					{"--set-string", "standby.hold=" + value},
				} {
					args := append([]string{"-f", postgres, "--set", "standby.enabled=true"}, extra...)
					if duration <= 23*time.Second {
						refuse(t, "standby.hold must exceed standby.minReadySeconds plus 18s", args...)
					} else {
						container, _ := chartMetronome(t, mustRender(t, args...)["Deployment"])
						if !slices.Equal(container.Args[len(container.Args)-3:], []string{"--standby", "--standby-hold", value}) {
							t.Fatalf("hold argument changed: %v", container.Args)
						}
					}
				}
			})
		}
		for _, minimum := range []string{"12", "25", "26", "9223372036854775807"} {
			refuse(t, "standby.hold must exceed standby.minReadySeconds plus 18s", "-f", postgres, "--set", "standby.enabled=true,standby.minReadySeconds="+minimum)
		}
		// The first upgrade must also establish the incumbent's grace before enabling standby.
		document := mustRender(t, "-f", postgres, "--set", "standby.enabled=false,terminationGracePeriodSeconds=30")["Deployment"]
		chartContains(t, document, "type: Recreate", "terminationGracePeriodSeconds: 30")
	})

	t.Run("lint", func(t *testing.T) {
		for _, values := range []string{postgres, sqlite} {
			if output, err := exec.Command(helm, "lint", "--strict", chart, "-f", values).CombinedOutput(); err != nil {
				t.Fatalf("helm lint: %v\n%s", err, output)
			}
			if output, err := exec.Command(helm, "lint", "--strict", chart, "-f", sqlite, "-f", branding).CombinedOutput(); err != nil {
				t.Fatalf("helm lint with branding: %v\n%s", err, output)
			}
		}
	})
	t.Run("defaults refuse", func(t *testing.T) {
		refuse(t, "image.tag")
		refuse(t, "database.postgres.existingSecret", "--set", "image.tag=1.4.2")
		refuse(t, "database.type must be postgres or sqlite", "-f", postgres, "--set", "database.type=mysql")
		refuse(t, "actor must be nonempty", "-f", postgres, "--set", "actor=")
	})
	t.Run("postgres", func(t *testing.T) {
		documents := mustRender(t, "-f", postgres, "--set", "database.sqlite.persistence.existingClaim=ignored")
		chartKinds(t, documents, "Deployment", "Service", "ConfigMap", "ServiceAccount")
		deployment := documents["Deployment"]
		chartContains(t, deployment, "replicas: 1", "type: Recreate", "- --db-env\n", "- METRONOME_DB\n",
			"- --config\n", "/etc/metronome/instance.json",
			"startupProbe:", "livenessProbe:", "readinessProbe:", "path: /healthz", "path: /readyz", "port: http",
			`image: "ghcr.io/jystringfellow/metronome:1.4.2"`, "name: METRONOME_ACTOR", `value: "metronome"`,
			"readOnlyRootFilesystem: true", "runAsUser: 65532", "automountServiceAccountToken: false",
			"mountPath: /etc/metronome", "readOnly: true", "mountPath: /tmp", "mountPath: /home/metronome")
		chartOmits(t, deployment, "- --db\n", "name: data\n", "mountPath: /data", "persistentVolumeClaim:", "command:", "name: brand\n")
		chartContains(t, documents["Service"], "type: ClusterIP", "targetPort: http")
		chartFileMode(t, deployment, map[string]string{"METRONOME_DB": "metronome-db/url", "GH_TOKEN": "metronome-github/token"})
	})
	t.Run("sqlite", func(t *testing.T) {
		documents := mustRender(t, "-f", sqlite)
		chartKinds(t, documents, "Deployment", "Service", "ConfigMap", "ServiceAccount", "PersistentVolumeClaim")
		chartContains(t, documents["PersistentVolumeClaim"], "helm.sh/resource-policy: keep", "ReadWriteOnce", "storage: 1Gi")
		chartOmits(t, documents["PersistentVolumeClaim"], "storageClassName:")
		chartContains(t, documents["Deployment"], "- --db\n", "- /data/metronome.db", "mountPath: /data", "claimName: test-metronome-data")
		chartOmits(t, documents["Deployment"], "METRONOME_DB", "--db-env")
		documents = mustRender(t, "-f", sqlite, "--set", "database.sqlite.persistence.existingClaim=example-data")
		chartKinds(t, documents, "Deployment", "Service", "ConfigMap", "ServiceAccount")
		chartContains(t, documents["Deployment"], "claimName: example-data")
	})
	t.Run("null maps", func(t *testing.T) {
		documents := mustRender(t, "-f", postgres, "--set", "podAnnotations=null", "--set", "podLabels=null")
		chartContains(t, documents["Deployment"], "checksum/config:", "app.kubernetes.io/name: metronome")
		documents = mustRender(t, "-f", sqlite, "--set", "database.sqlite.persistence.annotations=null")
		chartContains(t, documents["PersistentVolumeClaim"], "helm.sh/resource-policy: keep")
	})
	t.Run("config", func(t *testing.T) {
		example := chartExamples(t, "../../docs/configuration.md", "json", 1)[0]
		values := func(t *testing.T, config string) string {
			return chartValues(t, "config: "+strings.ReplaceAll(strings.TrimSpace(config), "\n", "\n  ")+"\n")
		}
		check := func(t *testing.T, config string) string {
			t.Helper()
			documents := mustRender(t, "-f", sqlite, "-f", values(t, config))
			rendered := chartConfig(t, documents["ConfigMap"])
			if _, err := instance.Parse(strings.NewReader(rendered)); err != nil {
				t.Fatalf("invalid rendered instance config: %v\n%s", err, rendered)
			}
			var source, actual any
			if err := json.Unmarshal([]byte(config), &source); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(rendered), &actual); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(source, actual) {
				t.Fatalf("rendered config differs from source:\n%s\n%s", config, rendered)
			}
			return chartChecksum(t, documents["Deployment"])
		}
		original := check(t, example)
		changed := check(t, strings.Replace(example, `"batch": 100`, `"batch": 1000`, 1))
		if original == changed {
			t.Fatal("config change did not change pod checksum")
		}
	})
	t.Run("legacy secrets", func(t *testing.T) {
		documents := mustRender(t, "-f", legacy)
		chartContains(t, documents["Deployment"], `name: "GH_TOKEN"`, "secretKeyRef:", `name: "metronome-github"`, `key: "token"`,
			"secretRef:", `name: "example-secrets"`, `name: "metronome-db"`, `key: "connection"`)
		container, projection := chartMetronome(t, documents["Deployment"])
		if projection != nil || slices.Contains(container.Args, "--secret-files-only") || slices.Contains(container.Args, "--secret-file") {
			t.Fatal("legacy deployment unexpectedly uses file mode")
		}
		chartOmits(t, documents["Deployment"], "secret-files", "METRONOME_DB_FILE")
	})
	t.Run("file only postgres", func(t *testing.T) {
		documents := mustRender(t, "-f", postgres, "--set-json", "secretFiles=[]")
		chartFileMode(t, documents["Deployment"], map[string]string{"METRONOME_DB": "metronome-db/url"})
	})
	t.Run("mixed file postgres", func(t *testing.T) {
		extra := chartValues(t, `
config:
  connectors:
    - {name: feed, kind: http, allowed_prefixes: ["https://example.com/"], token_envs: [EXAMPLE_BACKLOG_BEARER]}
authProxy:
  enabled: true
  image: {repository: example.com/acme/proxy, tag: "1"}
  secretEnv:
    - {name: PROXY_TOKEN, secretName: example-proxy, key: token}
secretFiles:
  - {name: GH_TOKEN, secretName: metronome-github, key: token}
  - {name: EXAMPLE_BACKLOG_BEARER, secretName: example-feed, key: bearer}
  - {name: METRONOME_GITHUB_APP_PRIVATE_KEY, secretName: example-app, key: app-key}
  - {name: METRONOME_BOARD_SESSION_KEY, secretName: example-board, key: session-key}
`)
		documents := mustRender(t, "-f", postgres, "-f", extra)
		chartFileMode(t, documents["Deployment"], map[string]string{
			"GH_TOKEN": "metronome-github/token", "METRONOME_DB": "metronome-db/url",
			"EXAMPLE_BACKLOG_BEARER": "example-feed/bearer", "METRONOME_GITHUB_APP_PRIVATE_KEY": "example-app/app-key",
			"METRONOME_BOARD_SESSION_KEY": "example-board/session-key",
		})
		chartContains(t, documents["Deployment"], "name: auth-proxy", `name: "PROXY_TOKEN"`, `name: "example-proxy"`)
	})
	t.Run("file sqlite", func(t *testing.T) {
		documents := mustRender(t, "-f", sqlite, "--set", "secretFiles[0].name=GH_TOKEN,secretFiles[0].secretName=example,secretFiles[0].key=token")
		chartFileMode(t, documents["Deployment"], map[string]string{"GH_TOKEN": "example/token"})
	})
	t.Run("file mode refusals", func(t *testing.T) {
		for _, test := range []struct{ label, values, expected string }{
			{"duplicates", `secretFiles: [{name: EXAMPLE, secretName: example, key: token}, {name: EXAMPLE, secretName: example, key: token}]`, "duplicate secretFiles"},
			{"empty secretName", `secretFiles: [{name: EXAMPLE, secretName: "", key: token}]`, "requires a nonempty secretName and key"},
			{"empty key", `secretFiles: [{name: EXAMPLE, secretName: example, key: ""}]`, "requires a nonempty secretName and key"},
			{"secretEnv", `secretEnv: [{name: EXAMPLE, secretName: example, key: token}]`, "secretEnv and envFromSecrets"},
			{"envFromSecrets", `envFromSecrets: [example]`, "secretEnv and envFromSecrets"},
			{"secretKeyRef", `extraEnv: [{name: EXAMPLE, valueFrom: {secretKeyRef: {name: example, key: token}}}]`, "extraEnv name"},
			{"known credential", `extraEnv: [{name: GH_TOKEN, value: ` + sentinel + `}]`, "extraEnv name"},
			{"db name", `extraEnv: [{name: METRONOME_DB, value: ` + sentinel + `}]`, "extraEnv name"},
			{"db path", `extraEnv: [{name: METRONOME_DB_FILE, value: ` + sentinel + `}]`, "extraEnv name"},
			{"secretFiles name", `secretFiles: [{name: EXAMPLE, secretName: example, key: token}]
extraEnv: [{name: EXAMPLE, value: ` + sentinel + `}]`, "extraEnv name"},
			{"secretFiles path", `secretFiles: [{name: EXAMPLE, secretName: example, key: token}]
extraEnv: [{name: EXAMPLE_FILE, value: ` + sentinel + `}]`, "extraEnv name"},
			{"app path collision", `secretFiles: [{name: METRONOME_GITHUB_APP_PRIVATE_KEY, secretName: example, key: key}]
extraEnv: [{name: METRONOME_GITHUB_APP_PRIVATE_KEY_FILE, value: /example}]`, "extraEnv name"},
			{"board key direct", `extraEnv: [{name: METRONOME_BOARD_SESSION_KEY, value: ` + sentinel + `}]`, "extraEnv name"},
			{"board key direct beside secretFiles", `secretFiles: [{name: METRONOME_BOARD_SESSION_KEY, secretName: example, key: key}]
extraEnv: [{name: METRONOME_BOARD_SESSION_KEY, value: ` + sentinel + `}]`, "extraEnv name"},
			{"board key path collision", `secretFiles: [{name: METRONOME_BOARD_SESSION_KEY, secretName: example, key: key}]
extraEnv: [{name: METRONOME_BOARD_SESSION_KEY_FILE, value: /example}]`, "extraEnv name"},
			{"board key duplicates", `secretFiles: [{name: METRONOME_BOARD_SESSION_KEY, secretName: example, key: key}, {name: METRONOME_BOARD_SESSION_KEY, secretName: other, key: key}]`, "duplicate secretFiles name METRONOME_BOARD_SESSION_KEY"},
			{"board key secretKeyRef", `extraEnv: [{name: METRONOME_BOARD_SESSION_KEY_FILE, valueFrom: {secretKeyRef: {name: example, key: token}}}]`, "extraEnv name"},
			{"board key path as secretFiles name", `secretFiles: [{name: METRONOME_BOARD_SESSION_KEY_FILE, secretName: example, key: key}]`, "invalid secretFiles name"},
			{"connector token_envs", `config: {connectors: [{token_envs: [EXAMPLE_BEARER]}]}
extraEnv: [{name: EXAMPLE_BEARER, value: ` + sentinel + `}]`, "extraEnv name"},
			{"connector token_env", `config: {connectors: [{token_env: EXAMPLE_BEARER}]}
extraEnv: [{name: EXAMPLE_BEARER, value: ` + sentinel + `}]`, "extraEnv name"},
			{"connector path collision", `config: {connectors: [{token_envs: [EXAMPLE_FILE]}]}
secretFiles: [{name: EXAMPLE, secretName: example, key: token}]`, "cannot also be a connector credential"},
			{"pattern", `extraEnv: [{name: EXAMPLE_PAT, value: ` + sentinel + `}]`, "extraEnv name"},
			{"postgres without asFile", `database: {postgres: {asFile: false}}`, "requires database.postgres.asFile=true"},
			{"sqlite with asFile", `database: {type: sqlite}`, "database.postgres.asFile requires database.type=postgres"},
			{"postgres missing Secret", `database: {postgres: {existingSecret: ""}}`, "database.postgres.existingSecret is required"},
			{"postgres missing key", `database: {postgres: {key: ""}}`, "requires a nonempty secretName and key"},
		} {
			t.Run(test.label, func(t *testing.T) {
				refuse(t, test.expected, "-f", postgres, "-f", chartValues(t, test.values))
			})
		}
		t.Run("native App path remains valid", func(t *testing.T) {
			mustRender(t, "-f", postgres, "--set", "extraEnv[0].name=METRONOME_GITHUB_APP_PRIVATE_KEY_FILE,extraEnv[0].value=/external/key")
		})
		t.Run("native board key path remains valid", func(t *testing.T) {
			documents := mustRender(t, "-f", postgres, "--set", "extraEnv[0].name=METRONOME_BOARD_SESSION_KEY_FILE,extraEnv[0].value=/external/board-key")
			chartContains(t, documents["Deployment"], "name: METRONOME_BOARD_SESSION_KEY_FILE\n              value: /external/board-key")
			chartOmits(t, documents["Deployment"], "name: METRONOME_BOARD_SESSION_KEY\n", `name: "METRONOME_BOARD_SESSION_KEY"`)
		})
		t.Run("native board key path beside other secret files", func(t *testing.T) {
			documents := mustRender(t, "-f", postgres, "--set-json", `secretFiles=[{"name":"GH_TOKEN","secretName":"example","key":"token"}]`,
				"--set", "extraEnv[0].name=METRONOME_BOARD_SESSION_KEY_FILE,extraEnv[0].value=/external/board-key")
			chartContains(t, documents["Deployment"], "name: METRONOME_BOARD_SESSION_KEY_FILE\n              value: /external/board-key")
		})
	})
	t.Run("board session key secret file", func(t *testing.T) {
		documents := mustRender(t, "-f", postgres, "--set-json", `secretFiles=[{"name":"METRONOME_BOARD_SESSION_KEY","secretName":"example-board","key":"session-key"}]`)
		chartFileMode(t, documents["Deployment"], map[string]string{"METRONOME_DB": "metronome-db/url", "METRONOME_BOARD_SESSION_KEY": "example-board/session-key"})
		chartContains(t, documents["Deployment"], "--secret-file", "METRONOME_BOARD_SESSION_KEY")
	})
	t.Run("legacy board key variable remains valid", func(t *testing.T) {
		mustRender(t, "-f", legacy, "--set", "extraEnv[0].name=METRONOME_BOARD_SESSION_KEY,extraEnv[0].value=example")
	})
	t.Run("name parity", func(t *testing.T) {
		for _, test := range []struct {
			name string
			ok   bool
		}{
			{"GH_TOKEN", true}, {"GITHUB_TOKEN", true}, {"GH_ENTERPRISE_TOKEN", true}, {"GITHUB_ENTERPRISE_TOKEN", true},
			{"METRONOME_GITHUB_APP_PRIVATE_KEY", true}, {"METRONOME_BOARD_SESSION_KEY", true}, {"METRONOME_DB", true}, {"EXAMPLE_BEARER", true}, {"_EXAMPLE_1", true},
			{"", false}, {"lower", false}, {"9EXAMPLE", false}, {"BAD-NAME", false}, {"EXAMPLE_FILE", false},
			{"PATH", false}, {"CURL_CA_BUNDLE", false}, {"METRONOME_TOKEN", false}, {"LC_ALL", false}, {"XDG_CONFIG_HOME", false},
			{"GIT_CONFIG", false}, {"GH_HOST", false}, {"GITHUB_ACTOR", false}, {"SSL_CERT_DIR", false}, {"GOMAXPROCS", false},
			{"LD_PRELOAD", false}, {"DYLD_LIBRARY_PATH", false}, {"SSH_AUTH_SOCK", false}, {"EXAMPLE_PROXY", false},
		} {
			t.Run(test.name, func(t *testing.T) {
				if test.ok {
					t.Setenv(test.name, "")
					if err := os.Unsetenv(test.name); err != nil {
						t.Fatal(err)
					}
					t.Setenv(test.name+"_FILE", "")
				}
				var out, stderr bytes.Buffer
				code := cli.Run(t.Context(), []string{"serve", "--secret-file", test.name}, &out, &stderr)
				want := "invalid --secret-file name"
				if test.ok {
					want = test.name + "_FILE is unset or empty"
				}
				if code != 2 || !strings.Contains(stderr.String(), want) {
					t.Fatal("binary name-rule mismatch", test.name)
				}
				data, err := json.Marshal([]map[string]string{{"name": test.name, "secretName": "example", "key": "token"}})
				if err != nil {
					t.Fatal(err)
				}
				args := []string{"-f", sqlite, "--set-json", "secretFiles=" + string(data)}
				switch {
				case test.name == "METRONOME_DB":
					refuse(t, "managed by database.postgres.asFile", args...)
				case test.ok:
					mustRender(t, args...)
				default:
					refuse(t, "invalid secretFiles name", args...)
				}
			})
		}
	})
	t.Run("branding", func(t *testing.T) {
		documents := mustRender(t, "-f", sqlite, "-f", branding)
		chartContains(t, documents["Deployment"], "- name: brand\n              mountPath: /etc/metronome-brand\n              readOnly: true",
			"- name: brand\n          configMap:\n            name: \"acme-brand\"")
		cfg, err := instance.Parse(strings.NewReader(chartConfig(t, documents["ConfigMap"])))
		b := cfg.Branding
		const dir = "/etc/metronome-brand/"
		if err != nil || b == nil || b.Name == nil || *b.Name != "Acme Delivery" || b.ShowMetronomeMark == nil || !b.ShowMark() ||
			b.Logo != dir+"logo.svg" || b.LogoDark != dir+"logo-dark.svg" || b.Favicon != dir+"icon.png" || b.Theme != dir+"theme.css" {
			t.Fatalf("bad rendered branding: %+v, %v", b, err)
		}
		refuse(t, "branding.files requires branding.existingConfigMap", "-f", sqlite, "--set", "branding.files.logo=logo.svg")
		refuse(t, "requires at least one branding.files key", "-f", sqlite, "--set", "branding.existingConfigMap=acme-brand")
		refuse(t, "not config.branding", "-f", sqlite, "-f", branding, "--set", "config.branding.logo=logo.svg")
		refuse(t, "must be a ConfigMap file key", "-f", sqlite, "-f", branding, "--set", "branding.files.logo=../logo.svg")
	})
	t.Run("ingress", func(t *testing.T) {
		refuse(t, "enable authProxy", "-f", postgres, "--set", "ingress.enabled=true")
		documents := mustRender(t, "-f", postgres, "--set", "ingress.enabled=true,ingress.allowWithoutProxy=true")
		chartKinds(t, documents, "Deployment", "Service", "ConfigMap", "ServiceAccount", "Ingress")
		chartContains(t, documents["Ingress"], `host: "metronome.example.com"`, "name: test-metronome", "name: http")
		refuse(t, "authProxy.image.repository", "-f", postgres, "--set", "authProxy.enabled=true")
		documents = mustRender(t, "-f", postgres, "-f", proxy)
		chartKinds(t, documents, "Deployment", "Service", "ConfigMap", "ServiceAccount", "Ingress")
		chartContains(t, documents["Deployment"], "- name: metronome\n", "- name: auth-proxy\n", "containerPort: 4180",
			"--upstream=http://127.0.0.1:7340", `name: "OAUTH2_PROXY_CLIENT_SECRET"`, `name: "metronome-proxy"`, "port: http")
		chartOmits(t, documents["Deployment"], "port: proxy\n")
		chartContains(t, documents["Service"], "targetPort: proxy")
		chartContains(t, documents["Ingress"], "secretName: metronome-tls")
		chartOmits(t, chartConfig(t, documents["ConfigMap"]), `"auth":`)
	})
	t.Run("board trusted proxies", func(t *testing.T) {
		for _, test := range []struct {
			name, origin, list, want string
			sidecar                  bool
		}{
			{"default", "https://board.example.com", "", `["127.0.0.1/32","::1/128"]`, true},
			{"explicit", "https://board.example.com", `["192.0.2.0/24"]`, `["192.0.2.0/24"]`, true},
			{"opt out", "https://board.example.com", `[]`, `[]`, true},
			{"no sidecar", "https://board.example.com", "", "", false},
			{"no board origin", "", "", "", true},
		} {
			t.Run(test.name, func(t *testing.T) {
				auth := "config:\n  auth:\n    issuer: https://issuer.example.com\n    audience: metronome\n    actor_claim: email\n    client_id: board\n"
				if test.origin != "" {
					auth += "    board_origin: " + test.origin + "\n"
				}
				if test.list != "" {
					auth += "    trusted_proxies: " + test.list + "\n"
				}
				args := []string{"-f", postgres, "-f", chartValues(t, auth)}
				if test.sidecar {
					args = append(args, "-f", proxy)
				}
				rendered := chartConfig(t, mustRender(t, args...)["ConfigMap"])
				if _, err := instance.Parse(strings.NewReader(rendered)); err != nil {
					t.Fatalf("invalid rendered config: %v", err)
				}
				var config struct{ Auth map[string]any }
				if err := json.Unmarshal([]byte(rendered), &config); err != nil {
					t.Fatal(err)
				}
				actual, present := config.Auth["trusted_proxies"]
				if test.want == "" {
					if present {
						t.Fatalf("trusted_proxies should be absent, got %v", actual)
					}
					return
				}
				encoded, err := json.Marshal(actual)
				if err != nil || string(encoded) != test.want {
					t.Fatalf("trusted_proxies = %s, want %s (error: %v)", encoded, test.want, err)
				}
			})
		}
	})
	t.Run("digest", func(t *testing.T) {
		digest := "sha256:" + strings.Repeat("a", 64)
		documents := mustRender(t, "-f", postgres, "--set", "image.digest="+digest)
		chartContains(t, documents["Deployment"], `image: "ghcr.io/jystringfellow/metronome@`+digest+`"`)
		chartOmits(t, documents["Deployment"], "ghcr.io/jystringfellow/metronome:1.4.2")
	})
}
