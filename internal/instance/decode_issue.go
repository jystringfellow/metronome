package instance

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strconv"
	"strings"

	"github.com/jystringfellow/metronome/internal/validation"
)

type memberDecodeError struct {
	workstream, message string
}

func (err *memberDecodeError) Error() string {
	return fmt.Sprintf("workstream %s members: %s", err.workstream, err.message)
}

type collaboratorDecodeError struct {
	workstream, message string
}

func (err *collaboratorDecodeError) Error() string {
	return fmt.Sprintf("workstream %s collaborators: %s", err.workstream, err.message)
}

func DecodeIssue(data []byte, err error) (string, string) {
	var syntax *json.SyntaxError
	if errors.As(err, &syntax) {
		return "<root>", fmt.Sprintf("invalid JSON at byte %d", syntax.Offset)
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return "<root>", fmt.Sprintf("incomplete JSON at byte %d", len(data)+1)
	}
	var collaborators *collaboratorDecodeError
	if errors.As(err, &collaborators) {
		return decodePath(data, reflect.TypeFor[Config](), "", err), "invalid configuration: " + collaborators.message
	}
	var members *memberDecodeError
	if errors.As(err, &members) {
		return decodePath(data, reflect.TypeFor[Config](), "", err), "invalid configuration: " + members.message
	}
	text := err.Error()
	if strings.HasPrefix(text, "expected exactly one JSON value") {
		return "<root>", "expected exactly one JSON value"
	}
	var mismatch *json.UnmarshalTypeError
	if errors.As(err, &mismatch) {
		return decodePath(data, reflect.TypeFor[Config](), "", err), "incorrect JSON type"
	}
	if strings.Contains(text, "json: unknown field ") {
		return decodePath(data, reflect.TypeFor[Config](), "", err), "unknown field"
	}
	return decodePath(data, reflect.TypeFor[Config](), "", err), "invalid configuration: " + text
}

func decodePath(data []byte, target reflect.Type, path string, err error) string {
	if path == "" {
		path = "<root>"
	}
	childPath := func(field any) string {
		if path == "<root>" {
			return fmt.Sprint(field)
		}
		return validation.Path(path, field)
	}
	probe := func(raw []byte, kind reflect.Type) bool {
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		failure := decoder.Decode(reflect.New(kind).Interface())
		if failure == nil {
			return false
		}
		var original, nested *json.UnmarshalTypeError
		if errors.As(err, &original) {
			return errors.As(failure, &nested) && original.Value == nested.Value && original.Type == nested.Type
		}
		return strings.HasSuffix(err.Error(), failure.Error())
	}
	for target.Kind() == reflect.Pointer {
		target = target.Elem()
	}
	if target == reflect.TypeFor[ReviewConfig]() {
		target = reflect.TypeFor[reviewWire]()
	}
	if target.Kind() == reflect.Slice {
		var entries []json.RawMessage
		if json.Unmarshal(data, &entries) == nil {
			for index, raw := range entries {
				if probe(raw, target.Elem()) {
					return decodePath(raw, target.Elem(), childPath(index), err)
				}
			}
		}
	}
	if target.Kind() != reflect.Struct && target.Kind() != reflect.Map {
		return path
	}
	var unknown string
	if _, suffix, found := strings.Cut(err.Error(), "json: unknown field "); found {
		unknown, _ = strconv.Unquote(suffix)
	}
	var fields []reflect.StructField
	if target.Kind() == reflect.Struct {
		fields = reflect.VisibleFields(target)
	}
	var members *memberDecodeError
	memberFailure := target == reflect.TypeFor[Workstream]() && errors.As(err, &members)
	var collaborators *collaboratorDecodeError
	collaboratorFailure := target == reflect.TypeFor[Workstream]() && errors.As(err, &collaborators)
	result := path
	_ = readObject(data, func(key string, raw json.RawMessage) error {
		if result != path {
			return nil
		}
		if target.Kind() == reflect.Map {
			if probe(raw, target.Elem()) {
				result = decodePath(raw, target.Elem(), childPath(key), err)
			}
			return nil
		}
		if collaboratorFailure && strings.EqualFold(key, "collaborators") {
			result = childPath("collaborators")
			return nil
		}
		if memberFailure && strings.EqualFold(key, "members") {
			result = childPath("members")
			return nil
		}
		for _, field := range fields {
			name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			if target == reflect.TypeFor[reviewWire]() && name == "trust" && strings.EqualFold(name, key) && probe(raw, reflect.TypeFor[[]string]()) {
				result = decodePath(raw, reflect.TypeFor[[]string](), childPath(name), err)
				return nil
			}
			if name != "" && strings.EqualFold(name, key) && probe(raw, field.Type) {
				result = decodePath(raw, field.Type, childPath(name), err)
				return nil
			}
		}
		if key == unknown || decodeErrorField(err.Error(), key) {
			result = childPath(key)
		}
		return nil
	})
	return result
}

func decodeErrorField(message, key string) bool {
	key = strings.ToLower(key)
	message = strings.ToLower(message)
	return strings.Contains(message, "duplicate configuration field "+strconv.Quote(key)) ||
		strings.Contains(message, "duplicate "+key) || strings.Contains(message, "field "+strconv.Quote(key)+" is not allowed") ||
		strings.Contains(message, ": "+key+" ") || strings.Contains(message, "team "+key+" ") ||
		strings.HasPrefix(message, key+" must ") || (key == "operators" && strings.HasPrefix(message, "operator identities"))
}
