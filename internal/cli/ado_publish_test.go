package cli_test

import (
	"bytes"
	"context"
	"io"
	"reflect"
	"strings"
	"testing"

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
