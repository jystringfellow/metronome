package secretenv

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/buildinfo"
	"golang.org/x/sys/unix"
)

func TestNames(t *testing.T) {
	config := []byte(`{"connectors":[
		{"kind":"ado","wiql":{"default":"/not-read.wiql"}},
		{"kind":"http","token_envs":["EXAMPLE_FEED","PATH","EXAMPLE_FEED","` + strings.Repeat("X", 257) + `"]},
		{"kind":"notion","token_env":"EXAMPLE_NOTION"}
	]}`)
	want := []string{"EXAMPLE_FEED", "EXAMPLE_NOTION", "GH_ENTERPRISE_TOKEN", "GH_TOKEN", "GITHUB_ENTERPRISE_TOKEN", "GITHUB_TOKEN",
		"METRONOME_GITHUB_APP_ID", "METRONOME_GITHUB_APP_INSTALLATION_ID", "METRONOME_GITHUB_APP_PRIVATE_KEY", "METRONOME_GITHUB_APP_PRIVATE_KEY_FILE", "METRONOME_SLACK_APP_TOKEN", "METRONOME_SLACK_BOT_TOKEN"}
	if got := Names("PATH", config); !slices.Equal(got, want) {
		t.Fatalf("reserved DB name or connector name included, or unexpected name order: %q", got)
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

func TestFailedExecClosesPipe(t *testing.T) {
	var reader int
	var pipe unix.Stat_t
	err := Handoff(samplePayload().Snapshot, []string{"metronome", "serve"}, ExecutableAtStartup(), func(_ string, _ []string, env []string) error {
		for _, item := range env {
			if marker, ok := strings.CutPrefix(item, Marker+"="); ok {
				fd, _, _ := strings.Cut(marker, ":")
				reader, _ = strconv.Atoi(fd)
			}
		}
		if reader <= 2 || unix.Fstat(reader, &pipe) != nil {
			t.Error("exec did not get a valid pipe reader")
		} else if wire, err := readPipeForExec(reader); err != nil || len(wire) == 0 {
			t.Errorf("exec did not get a complete pipe with a closed writer: %v", err)
		}
		return errors.New("example exec failure")
	})
	var stat unix.Stat_t
	if err != ErrHandoff || reader <= 2 || (unix.Fstat(reader, &stat) == nil && stat.Dev == pipe.Dev && stat.Ino == pipe.Ino) {
		t.Fatalf("expected closed descriptors and fixed failure, got %v", err)
	}
}

func TestReadBounded(t *testing.T) {
	read := 0
	_, err := readBounded(func(buffer []byte) (int, error) {
		if len(buffer) != Limit+1-read || cap(buffer) != len(buffer) {
			t.Fatalf("read buffer exceeds remaining allowance: %d/%d after %d bytes", len(buffer), cap(buffer), read)
		}
		size := min(4096, len(buffer))
		read += size
		return size, nil
	})
	if read != Limit+1 || err != ErrReceive {
		t.Fatalf("oversize read: %d bytes, %v", read, err)
	}
}

func readPipeForExec(reader int) ([]byte, error) {
	if err := unix.SetNonblock(reader, true); err != nil {
		return nil, err
	}
	var buffer [Limit + 1]byte
	size, err := unix.Read(reader, buffer[:])
	if err != nil {
		return nil, err
	}
	if next, err := unix.Read(reader, buffer[size:]); err != nil || next != 0 {
		return nil, errors.New("expected EOF")
	}
	return buffer[:size], nil
}
