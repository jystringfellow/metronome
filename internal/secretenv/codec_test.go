package secretenv

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/buildinfo"
)

func TestNames(t *testing.T) {
	config := []byte(`{"connectors":[
		{"kind":"ado","wiql":{"default":"/not-read.wiql"}},
		{"kind":"http","token_envs":["EXAMPLE_FEED","PATH","EXAMPLE_FEED","` + strings.Repeat("X", 257) + `"]},
		{"kind":"notion","token_env":"EXAMPLE_NOTION"}
	]}`)
	want := []string{"EXAMPLE_FEED", "EXAMPLE_NOTION", "GH_ENTERPRISE_TOKEN", "GH_TOKEN", "GITHUB_ENTERPRISE_TOKEN", "GITHUB_TOKEN",
		"METRONOME_BOARD_SESSION_KEY", "METRONOME_BOARD_SESSION_KEY_FILE", "METRONOME_GITHUB_APP_ID", "METRONOME_GITHUB_APP_INSTALLATION_ID", "METRONOME_GITHUB_APP_PRIVATE_KEY", "METRONOME_GITHUB_APP_PRIVATE_KEY_FILE", "METRONOME_SLACK_APP_TOKEN", "METRONOME_SLACK_BOT_TOKEN"}
	if got := Names("PATH", config); !slices.Equal(got, want) {
		t.Fatalf("reserved DB name or connector name included, or unexpected name order: %q", got)
	}
	for _, name := range []string{"METRONOME_GITHUB_TOKEN", "METRONOME_GITHUB_TOKEN_ERROR", "METRONOME_GITHUB_TOKEN_EXAMPLE", "metronome_github_token_example",
		"METRONOME_BOARD_SESSION_KEY", "METRONOME_BOARD_SESSION_KEY_FILE"} {
		if got := Names(name, config); !slices.Equal(got, want) {
			t.Fatalf("reserved DB name included: %s", name)
		}
	}
	if got := Names("METRONOME_TEST_DB", config); !slices.Equal(got, append(slices.Clone(want), "METRONOME_TEST_DB")) {
		t.Fatalf("permitted DB name missing: %q", got)
	}
	if got := Names("", append(config, '!')); !slices.Equal(got, want[2:]) {
		t.Fatalf("malformed config contributed names: %q", got)
	}
}

func samplePayload() Payload {
	return Payload{Nonce: [16]byte{1}, Build: buildinfo.Info{Version: "v0.0.0", Commit: "example", Modified: new(false)},
		Argv: ArgvDigest([]string{"metronome", "serve", "--config=example"}), Snapshot: Snapshot{
			ConfigPresent: true, Config: []byte("\xff=\n"), Entries: map[string]Entry{
				"SET": {Set: true, Value: "value=\xff\n"}, "EMPTY": {Set: true}, "UNSET": {},
			}, Files: map[string]string{"FILE_VALUE": "bytes=\xff\n"},
		}}
}

func TestCodecByteExact(t *testing.T) {
	payload := samplePayload()
	wire, err := Encode(payload)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Decode(wire)
	if err != nil || !reflect.DeepEqual(got, payload) {
		t.Fatalf("round trip failed: %v", err)
	}
	for length := range len(wire) {
		if _, err := Decode(wire[:length]); err == nil {
			t.Fatalf("accepted truncated payload of %d bytes", length)
		}
	}
	if _, err := Decode(append(wire, 0)); err == nil {
		t.Fatal("accepted trailing bytes")
	}
	if ArgvDigest([]string{"ab", "c"}) == ArgvDigest([]string{"a", "bc"}) {
		t.Fatal("argv boundaries not framed")
	}
	payload.Config = make([]byte, Limit)
	_, err = Encode(payload)
	var size SizeError
	if !errors.As(err, &size) || size.Size != Limit+len(wire)-3 || !strings.Contains(err.Error(), fmt.Sprintf("limit %d bytes", Limit)) {
		t.Fatalf("unexpected size failure: %v", err)
	}
}

func FuzzDecode(f *testing.F) {
	wire, err := Encode(samplePayload())
	if err != nil {
		f.Fatal(err)
	}
	f.Add(wire)
	f.Add([]byte(header))
	f.Fuzz(func(t *testing.T, wire []byte) {
		payload, err := Decode(wire)
		if err != nil {
			return
		}
		encoded, err := Encode(payload)
		if err != nil || len(encoded) != len(wire) {
			t.Fatalf("accepted inconsistent lengths: %v", err)
		}
	})
}
