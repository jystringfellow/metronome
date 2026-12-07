package cli_test

import (
	"bytes"
	"context"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/cli"
	"github.com/jystringfellow/metronome/internal/github"
)

type publisherStub func(github.PublishOptions, io.Reader) error

func (p publisherStub) Publish(_ context.Context, options github.PublishOptions, input io.Reader, _, _ io.Writer) error {
	return p(options, input)
}

func TestGitHubPublisherFlagsAndInput(t *testing.T) {
	t.Setenv("METRONOME_PUBLISHER_STATE", "state.json")
	input := `{"transition":"done","ref":"MET-18"}`
	calls := 0
	stub := publisherStub(func(options github.PublishOptions, reader io.Reader) error {
		calls++
		data, err := io.ReadAll(reader)
		if err != nil || string(data) != input || options.Project.Owner != "acme" || options.Project.Number != 3 || options.Instance != "laptop-a" || options.Field != "Workflow" || options.StateFile != "state.json" || options.Assignee != "pat" || options.Mapping["claimed"] != "Working" || options.Mapping["submitted"] != "" {
			t.Fatal(options, string(data), err)
		}
		return nil
	})
	var out, notes bytes.Buffer
	deps := cli.Deps{Projects: stub, Stdin: strings.NewReader(input)}
	args := []string{"github", "publish", "--project", "acme/3", "--instance", "laptop-a", "--status-field", "Workflow", "--assignee", "pat", "--map", "claimed=Working", "--map", "submitted="}
	if code := cli.RunWithDeps(t.Context(), args, &out, &notes, deps); code != 0 {
		t.Fatal(code, notes.String())
	}
	for _, args := range [][]string{{"github", "publish"}, {"github", "publish", "--project", "acme/3"}, {"github", "publish", "--project", "acme/3", "--instance", "laptop-a", "--map", "unknown=Done"}} {
		if code := cli.RunWithDeps(t.Context(), args, &out, &notes, deps); code != 2 {
			t.Fatal(args, code)
		}
	}
	if calls != 1 {
		t.Fatal(calls)
	}
}

func TestGitHubCommentPublisherFlags(t *testing.T) {
	calls := 0
	stub := publisherStub(func(options github.PublishOptions, _ io.Reader) error {
		calls++
		if options.Claim != "comment" || options.ClaimLogin != "pat" || options.Project.Owner != "" {
			t.Fatal(options)
		}
		return nil
	})
	var out, notes bytes.Buffer
	base := []string{"github", "publish", "--instance=a"}
	for _, flags := range [][]string{nil, {"--claim=invalid"}, {"--claim=comment", "--claim-login="}, {"--claim=comment", "--claim-login=bad\n"}, {"--claim=comment", "--assignee="}, {"--claim=comment", "--map=claimed="}, {"--claim=comment", "--status-field=Status"}, {"--claim=comment", "--label="}, {"--claim=comment", "--label=a,b"}} {
		if code := cli.RunWithDeps(t.Context(), append(slices.Clone(base), flags...), &out, &notes, cli.Deps{Projects: stub}); code != 2 {
			t.Fatal(flags, code, notes.String())
		}
	}
	if code := cli.RunWithDeps(t.Context(), append(base, "--claim=comment", "--claim-login=pat"), &out, &notes, cli.Deps{Projects: stub}); code != 0 || calls != 1 {
		t.Fatal(code, calls, notes.String())
	}
}

func TestGitHubCommentPublisherLabelAndProject(t *testing.T) {
	for _, project := range []string{"", "acme/3"} {
		var notes bytes.Buffer
		called := false
		stub := publisherStub(func(options github.PublishOptions, _ io.Reader) error {
			called = true
			if options.Label != "work: ready & next" || (options.Project.Owner != "") != (project != "") {
				t.Fatal(options)
			}
			return nil
		})
		args := []string{"github", "publish", "--claim=comment", "--instance=a", "--label=work: ready & next"}
		if project != "" {
			args = append(args, "--project="+project)
		}
		if code := cli.RunWithDeps(t.Context(), args, io.Discard, &notes, cli.Deps{Projects: stub}); code != 0 || !called {
			t.Fatal(code, notes.String())
		}
	}
}

func TestGitHubLabelPublisherRejectsExplicitLabel(t *testing.T) {
	for _, claim := range []string{"", "--claim=label"} {
		args := []string{"github", "publish", "--project=acme/3", "--instance=a", "--label=metronome"}
		if claim != "" {
			args = append(args, claim)
		}
		var notes bytes.Buffer
		stub := publisherStub(func(github.PublishOptions, io.Reader) error { t.Fatal("publisher called"); return nil })
		if code := cli.RunWithDeps(t.Context(), args, io.Discard, &notes, cli.Deps{Projects: stub}); code != 2 || !strings.Contains(notes.String(), "--label is not supported with --claim=label") {
			t.Fatal(code, notes.String())
		}
	}
}

func TestGitHubPublisherAuthorFailureExit(t *testing.T) {
	var notes bytes.Buffer
	stub := publisherStub(func(github.PublishOptions, io.Reader) error {
		return &github.ClaimAuthorError{Message: "author mismatch; correct credentials"}
	})
	code := cli.RunWithDeps(t.Context(), []string{"github", "publish", "--claim=comment", "--instance=a"}, io.Discard, &notes, cli.Deps{Projects: stub})
	if code != 78 || !strings.Contains(notes.String(), "author mismatch; correct credentials") {
		t.Fatal(code, notes.String())
	}
}
