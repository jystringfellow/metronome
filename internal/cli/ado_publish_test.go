package cli_test

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jystringfellow/metronome/internal/ado"
	"github.com/jystringfellow/metronome/internal/cli"
)

type adoPublisherStub func(ado.PublishOptions, io.Reader) error

func (stub adoPublisherStub) Publish(_ context.Context, options ado.PublishOptions, input io.Reader, _, _ io.Writer) error {
	return stub(options, input)
}

func TestADOPublisherTypeMaps(t *testing.T) {
	base := []string{"ado", "publish", "--org=https://dev.azure.com/example", "--project=acme", "--instance=laptop-a", "--assignee=pat@example.com"}
	var out, notes bytes.Buffer
	stub := adoPublisherStub(func(options ado.PublishOptions, _ io.Reader) error {
		if !reflect.DeepEqual(options.Mapping, map[string]string{"done": "Done"}) || !reflect.DeepEqual(options.TypeMapping, map[string]map[string]string{
			"Feature": {"claimed": "In Progress", "done": "", "merged": ""}, "Task": {},
		}) {
			t.Fatal(options)
		}
		return nil
	})
	args := append(base, "--no-default-map", "--map=done=Done", "--map=Feature:claimed=In Progress", "--map=feature:done=", "--map=Feature:merged=", "--map=Task:=")
	if code := cli.RunWithDeps(t.Context(), args, &out, &notes, cli.Deps{ADOPublisher: stub}); code != 0 {
		t.Fatal(code, notes.String())
	}
	for _, flags := range [][]string{{"--map=:claimed=Done"}, {"--map=Claimed:done=Done"}, {"--map=Feature:unknown=Done"}, {"--map=Feature:=Done"}, {"--map=Feature:=", "--map=feature:done=Done"}} {
		if code := cli.RunWithDeps(t.Context(), append(base, flags...), &out, &notes, cli.Deps{ADOPublisher: stub}); code != 2 {
			t.Fatal(flags, code, notes.String())
		}
	}
}

func TestADOPublisherFlags(t *testing.T) {
	t.Setenv("METRONOME_PUBLISHER_STATE", "state.json")
	input := `{"seq":1,"item_id":"I1","ref":"AB#12","transition":"claimed"}`
	args := []string{"ado", "publish", "--org", " https://dev.azure.com/example/ ", "--project", " acme ", "--instance", "laptop-a", "--assignee", " pat@example.com ", "--map", "claimed=Working", "--map", "done=", "--process", "agile"}
	stub := adoPublisherStub(func(options ado.PublishOptions, reader io.Reader) error {
		data, err := io.ReadAll(reader)
		if err != nil || string(data) != input || options.Org != "https://dev.azure.com/example" || options.Project != "acme" || options.Instance != "laptop-a" || options.Assignee != "pat@example.com" || options.StateFile != "state.json" || options.Mapping["claimed"] != "Working" || options.Mapping["done"] != "" || options.Mapping["adopted"] != "Active" {
			t.Fatal(options, string(data), err)
		}
		return nil
	})
	var out, notes bytes.Buffer
	if code := cli.RunWithDeps(t.Context(), args, &out, &notes, cli.Deps{ADOPublisher: stub, Stdin: strings.NewReader(input)}); code != 0 {
		t.Fatal(code, notes.String())
	}
	for _, invalid := range [][]string{{"ado"}, {"ado", "nope"}, args[:2], args[:4], args[:6], args[:8], append(args, "--org", "bad"), append(args, "--instance", "A"), append(args, "--assignee", "\npat"), append(args, "--process", "waterfall"), append(args, "--map", "unknown=Done"), append(args, "--map", "claimed")} {
		if code := cli.RunWithDeps(t.Context(), invalid, &out, &notes, cli.Deps{ADOPublisher: adoPublisherStub(func(ado.PublishOptions, io.Reader) error { t.Fatal("unexpected publisher call"); return nil })}); code != 2 {
			t.Fatal(invalid, code, notes.String())
		}
	}
}

func TestADOPublisherWiring(t *testing.T) {
	t.Setenv("METRONOME_PUBLISHER_STATE", "")
	var out, notes bytes.Buffer
	calls := 0
	az := ado.AZ{Run: func(_ context.Context, args ...string) ([]byte, error) {
		calls++
		if args[7] != "workitemsbatch" {
			t.Fatal(args)
		}
		return []byte(`{"count":1,"value":[{"id":12,"rev":3,"fields":{"System.TeamProject":"acme","System.State":"Committed","System.AssignedTo":{"uniqueName":"pat@example.com"},"System.Tags":"metronome:claimed:laptop-a"}}]}`), nil
	}}
	args := []string{"ado", "publish", "--org", "https://dev.azure.com/example", "--project", "acme", "--instance", "laptop-a", "--assignee", "pat@example.com"}
	input := `{"seq":1,"item_id":"I1","ref":"AB#12","transition":"claimed"}`
	if code := cli.RunWithDeps(t.Context(), args, &out, &notes, cli.Deps{Boards: az, Stdin: strings.NewReader(input)}); code != 0 || calls != 1 || out.Len() != 0 || !strings.Contains(notes.String(), "not persisted") {
		t.Fatal(code, calls, out.String(), notes.String())
	}
}

func TestADOMirrorFlags(t *testing.T) {
	t.Setenv("METRONOME_PUBLISHER_STATE", "state.json")
	t.Setenv("METRONOME_BOARD_URL", "https://example.com/board")
	t.Setenv("METRONOME_PUBLISH_ROUND", "round-a")
	t.Setenv("METRONOME_PUBLISHER_CONFIG", "")
	base := []string{"ado", "publish", "--org=https://dev.azure.com/example", "--project=acme", "--instance=laptop-a", "--assignee=pat@example.com"}
	var out, notes bytes.Buffer
	calls := 0
	stub := adoPublisherStub(func(o ado.PublishOptions, _ io.Reader) error {
		calls++
		if o.SliceType != "Task" || !o.SliceSinceSet || o.SliceSince != 0 || o.ServerCutover || o.MaxChildrenPerItem != 10 || o.BoardURL != "https://example.com/board" || o.RoundID != "round-a" || !o.ConfigSet || o.Config != "" {
			t.Fatal(o)
		}
		return nil
	})
	if code := cli.RunWithDeps(t.Context(), append(slices.Clone(base), "--slice-type=Task", "--slice-since=0"), &out, &notes, cli.Deps{ADOPublisher: stub}); code != 0 || calls != 1 {
		t.Fatal(code, notes.String(), calls)
	}
	for _, flags := range [][]string{
		{"--slice-type=Task"}, {"--slice-type=Task", "--slice-since=0", "--server-cutover"}, {"--slice-type=Task", "--slice-since=0", "--server-cutover=false"}, {"--slice-since=0"}, {"--max-children-per-item=10"}, {"--server-cutover=false"},
		{"--slice-type=Task", "--slice-since=-1"}, {"--slice-type=Task", "--slice-since=0", "--max-children-per-item=0"},
		{"--slice-type=Task", "--slice-since=0", "--board-url=https://user:pass@example.com"}, {"--slice-type=Task", "--slice-since=0", "--board-url=javascript:bad"},
	} {
		if code := cli.RunWithDeps(t.Context(), append(slices.Clone(base), flags...), &out, &notes, cli.Deps{ADOPublisher: stub}); code != 2 || calls != 1 {
			t.Fatal(flags, code, notes.String(), calls)
		}
	}
	t.Setenv("METRONOME_PUBLISHER_STATE", "")
	if code := cli.RunWithDeps(t.Context(), append(base, "--slice-type=Task", "--slice-since=0"), &out, &notes, cli.Deps{ADOPublisher: stub}); code != 2 || calls != 1 {
		t.Fatal(code, calls)
	}
}

func TestADOMirrorDepartureInputsAndBoardOverride(t *testing.T) {
	t.Setenv("METRONOME_PUBLISHER_STATE", "state.json")
	t.Setenv("METRONOME_BOARD_URL", "https://example.com/from-env")
	base := []string{"ado", "publish", "--org=https://dev.azure.com/example", "--project=acme", "--instance=laptop-a", "--assignee=pat@example.com", "--slice-type=Task", "--slice-since=0", "--board-url=https://example.com/from-flag"}
	for _, test := range []struct {
		name, contents string
		missing        bool
		valid          bool
	}{
		{name: "valid", contents: `{"AB#12":42}`, valid: true},
		{name: "missing file", missing: true},
		{name: "malformed JSON", contents: `{"AB#12":`},
		{name: "empty ref", contents: `{"":42}`},
		{name: "zero sequence", contents: `{"AB#12":0}`},
		{name: "negative sequence", contents: `{"AB#12":-1}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "departures.json")
			if !test.missing {
				if err := os.WriteFile(path, []byte(test.contents), 0600); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("METRONOME_PUBLISHER_ADOPTED_AWAY", path)
			calls := 0
			var out, notes bytes.Buffer
			stub := adoPublisherStub(func(o ado.PublishOptions, _ io.Reader) error {
				calls++
				if !test.valid {
					t.Fatal("invalid input reached publisher")
				}
				if !reflect.DeepEqual(o.AdoptedAway, map[string]int64{"AB#12": 42}) || o.BoardURL != "https://example.com/from-flag" {
					t.Fatal(o)
				}
				return nil
			})
			code := cli.RunWithDeps(t.Context(), base, &out, &notes, cli.Deps{ADOPublisher: stub})
			if test.valid {
				if code != 0 || calls != 1 {
					t.Fatal(code, calls, notes.String())
				}
			} else if code == 0 || calls != 0 {
				t.Fatal(code, calls, notes.String())
			}
		})
	}
}

func TestADOChildSliceDropMap(t *testing.T) {
	var out, notes bytes.Buffer
	called := false
	stub := adoPublisherStub(func(options ado.PublishOptions, reader io.Reader) error {
		called = true
		if value, present := options.TypeMapping["Task"]["slice_dropped"]; !present || value != "" {
			t.Fatal(options)
		}
		return nil
	})
	args := []string{"ado", "publish", "--org", "https://dev.azure.com/example", "--project", "acme", "--instance", "laptop-a", "--assignee", "pat@example.com", "--map=Task:slice_dropped="}
	if code := cli.RunWithDeps(t.Context(), args, &out, &notes, cli.Deps{ADOPublisher: stub}); code != 0 || !called {
		t.Fatal(code, notes.String())
	}
}

func TestADOMirrorRetryFlags(t *testing.T) {
	t.Setenv("METRONOME_PUBLISHER_STATE", "state.json")
	base := []string{"ado", "publish", "--org=https://dev.azure.com/example", "--project=acme", "--instance=laptop-a", "--assignee=pat@example.com"}
	var got *ado.RetryPolicy
	stub := adoPublisherStub(func(o ado.PublishOptions, _ io.Reader) error {
		got = o.Retry
		return nil
	})
	var out, notes bytes.Buffer
	mirror := append(slices.Clone(base), "--slice-type=Task", "--slice-since=0")
	if code := cli.RunWithDeps(t.Context(), mirror, &out, &notes, cli.Deps{ADOPublisher: stub}); code != 0 || got == nil || *got != ado.DefaultRetryPolicy || got.CreateMinAge != 24*time.Hour {
		t.Fatal(code, notes.String(), got)
	}
	custom := append(slices.Clone(mirror), "--create-retry-limit=2", "--update-retry-limit=3", "--retire-retry-limit=4", "--lookup-retry-limit=5", "--create-min-age=90m")
	if code := cli.RunWithDeps(t.Context(), custom, &out, &notes, cli.Deps{ADOPublisher: stub}); code != 0 || *got != (ado.RetryPolicy{Create: 2, Update: 3, Retire: 4, Lookup: 5, CreateMinAge: 90 * time.Minute}) {
		t.Fatal(code, notes.String(), got)
	}
	if code := cli.RunWithDeps(t.Context(), append(slices.Clone(mirror), "--create-min-age=0s"), &out, &notes, cli.Deps{ADOPublisher: stub}); code != 0 || got.CreateMinAge != 0 {
		t.Fatal(code, got)
	}
	got = nil
	for _, flags := range [][]string{
		append(slices.Clone(mirror), "--create-retry-limit=0"), append(slices.Clone(mirror), "--update-retry-limit=-1"),
		append(slices.Clone(mirror), "--retire-retry-limit=0"), append(slices.Clone(mirror), "--lookup-retry-limit=0"),
		append(slices.Clone(mirror), "--create-min-age=-1h"), append(slices.Clone(base), "--create-min-age=1h"),
		append(slices.Clone(base), "--retire-retry-limit=3"),
	} {
		if code := cli.RunWithDeps(t.Context(), flags, &out, &notes, cli.Deps{ADOPublisher: stub}); code != 2 || got != nil {
			t.Fatal(flags, code, got)
		}
	}
}
