package secretenv

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jystringfellow/metronome/internal/buildinfo"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/processenv"
)

const (
	Marker = "METRONOME_SECRET_HANDOFF"
	Limit  = 64 * 1024
	header = "MTRS\x02"
)

var (
	ErrHandoff = errors.New("startup secret handoff failed")
	ErrReceive = errors.New("invalid startup secret handoff")
)

type SizeError struct{ Size int }

func (err SizeError) Error() string {
	return fmt.Sprintf("startup secret handoff is %d bytes (limit %d bytes)", err.Size, Limit)
}

func GitHubNames() [4]string {
	return [4]string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN"}
}

func Names(dbEnv string, config []byte) []string {
	names := []string{"METRONOME_BOARD_SESSION_KEY", "METRONOME_BOARD_SESSION_KEY_FILE", "METRONOME_GITHUB_APP_ID", "METRONOME_GITHUB_APP_INSTALLATION_ID",
		"METRONOME_GITHUB_APP_PRIVATE_KEY", "METRONOME_GITHUB_APP_PRIVATE_KEY_FILE", processenv.SlackBotToken, processenv.SlackAppToken}
	github := GitHubNames()
	names = append(names, github[:]...)
	names = append(names, instance.TokenEnvNames(config)...)
	if instance.ValidDBEnv(dbEnv) {
		names = append(names, dbEnv)
	}
	slices.Sort(names)
	return slices.Compact(names)
}

type Entry struct {
	Value string
	Set   bool
}

type Snapshot struct {
	ConfigPresent bool
	Config        []byte
	Entries       map[string]Entry
	Files         map[string]string
}

type Payload struct {
	Nonce [16]byte
	Build buildinfo.Info
	Argv  [sha256.Size]byte
	Snapshot
}

func ArgvDigest(argv []string) [sha256.Size]byte {
	digest := sha256.New()
	for _, arg := range argv {
		var size [8]byte
		binary.BigEndian.PutUint64(size[:], uint64(len(arg)))
		_, _ = digest.Write(size[:])
		_, _ = digest.Write([]byte(arg))
	}
	var result [sha256.Size]byte
	digest.Sum(result[:0])
	return result
}

func Encode(payload Payload) ([]byte, error) {
	size := len(header) + len(payload.Nonce) + len(payload.Argv) + 1 + 1 + 4*5 +
		len(payload.Build.Version) + len(payload.Build.Commit) + len(payload.Config)
	for name, entry := range payload.Entries {
		size += 9 + len(name) + len(entry.Value)
	}
	for name, value := range payload.Files {
		size += 8 + len(name) + len(value)
	}
	if size > Limit {
		return nil, SizeError{Size: size}
	}
	wire := make([]byte, 0, size)
	wire = append(wire, header...)
	wire = append(wire, payload.Nonce[:]...)
	wire = appendString(wire, payload.Build.Version)
	wire = appendString(wire, payload.Build.Commit)
	wire = append(wire, modifiedByte(payload.Build.Modified))
	wire = append(wire, payload.Argv[:]...)
	wire = append(wire, boolByte(payload.ConfigPresent))
	wire = binary.BigEndian.AppendUint32(wire, uint32(len(payload.Config)))
	wire = append(wire, payload.Config...)
	wire = binary.BigEndian.AppendUint32(wire, uint32(len(payload.Entries)))
	for _, name := range slices.Sorted(maps.Keys(payload.Entries)) {
		entry := payload.Entries[name]
		wire = appendString(wire, name)
		wire = append(wire, boolByte(entry.Set))
		wire = appendString(wire, entry.Value)
	}
	wire = binary.BigEndian.AppendUint32(wire, uint32(len(payload.Files)))
	for _, name := range slices.Sorted(maps.Keys(payload.Files)) {
		wire = appendString(wire, name)
		wire = appendString(wire, payload.Files[name])
	}
	return wire, nil
}

func boolByte(value bool) byte {
	if value {
		return 1
	}
	return 0
}

func modifiedByte(value *bool) byte {
	if value == nil {
		return 0
	}
	return 1 + boolByte(*value)
}

func appendString(wire []byte, value string) []byte {
	return append(binary.BigEndian.AppendUint32(wire, uint32(len(value))), value...)
}

type decoder struct {
	rest []byte
	bad  bool
}

func (dec *decoder) take(size uint32) []byte {
	if uint64(size) > uint64(len(dec.rest)) {
		dec.bad = true
		return nil
	}
	data := dec.rest[:size]
	dec.rest = dec.rest[size:]
	return data
}

func (dec *decoder) number() uint32 {
	if data := dec.take(4); data != nil {
		return binary.BigEndian.Uint32(data)
	}
	return 0
}

func (dec *decoder) field() []byte { return dec.take(dec.number()) }

func (dec *decoder) tag(maximum byte) byte {
	if data := dec.take(1); data != nil && data[0] <= maximum {
		return data[0]
	}
	dec.bad = true
	return 0
}

func Decode(wire []byte) (Payload, error) {
	var payload Payload
	if len(wire) > Limit || len(wire) < len(header) || string(wire[:len(header)]) != header {
		return Payload{}, ErrReceive
	}
	dec := decoder{rest: wire[len(header):]}
	copy(payload.Nonce[:], dec.take(16))
	payload.Build.Version = string(dec.field())
	payload.Build.Commit = string(dec.field())
	if modified := dec.tag(2); modified != 0 {
		payload.Build.Modified = new(modified == 2)
	}
	copy(payload.Argv[:], dec.take(sha256.Size))
	payload.ConfigPresent = dec.tag(1) == 1
	payload.Config = dec.field()
	count := dec.number()
	if dec.bad || (!payload.ConfigPresent && len(payload.Config) != 0) || count > uint32(len(dec.rest)/10) {
		return Payload{}, ErrReceive
	}
	payload.Entries = make(map[string]Entry, count)
	for range count {
		name := string(dec.field())
		set := dec.tag(1) == 1
		value := string(dec.field())
		if _, exists := payload.Entries[name]; dec.bad || exists || name == "" || strings.ContainsAny(name, "=\x00") || (!set && value != "") {
			return Payload{}, ErrReceive
		}
		payload.Entries[name] = Entry{Value: value, Set: set}
	}
	files := dec.number()
	if dec.bad || files > uint32(len(dec.rest)/10) {
		return Payload{}, ErrReceive
	}
	if files != 0 {
		payload.Files = make(map[string]string, files)
	}
	for range files {
		name, value := string(dec.field()), string(dec.field())
		if _, exists := payload.Files[name]; dec.bad || exists || name == "" || strings.ContainsAny(name, "=\x00") || value == "" || strings.ContainsRune(value, 0) {
			return Payload{}, ErrReceive
		}
		payload.Files[name] = value
	}
	if len(dec.rest) != 0 {
		return Payload{}, ErrReceive
	}
	return payload, nil
}
