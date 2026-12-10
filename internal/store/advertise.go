package store

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// advertisePrefix marks a PostgreSQL application_name as a metronome writer
// address. The writer sets it on the connection that holds the writer lock, so
// the advertisement lives and dies with the lock and needs no schema change.
const advertisePrefix = "mtr-writer="

// maxApplicationName is PostgreSQL's NAMEDATALEN-1: longer names are truncated.
const maxApplicationName = 63

type storeOptions struct {
	advertise string
	writer    func(string)
	retry     func(error)
}

type storeOptionsKey struct{}

func optionsFrom(ctx context.Context) storeOptions {
	options, _ := ctx.Value(storeOptionsKey{}).(storeOptions)
	return options
}

// WithAdvertiseURL makes a writer or standby opened with the returned context
// publish url as the address where the writer serves HTTP. Standbys read it to
// forward requests to the writer.
func WithAdvertiseURL(ctx context.Context, url string) context.Context {
	options := optionsFrom(ctx)
	options.advertise = url
	return context.WithValue(ctx, storeOptionsKey{}, options)
}

// WithStandbyObserver registers callbacks for a standby opened with the
// returned context. writer receives the current writer's advertised address
// whenever it changes ("" when there is none). retry receives each error a
// standby survives by reconnecting.
func WithStandbyObserver(ctx context.Context, writer func(string), retry func(error)) context.Context {
	options := optionsFrom(ctx)
	options.writer, options.retry = writer, retry
	return context.WithValue(ctx, storeOptionsKey{}, options)
}

// ValidateAdvertiseURL accepts scheme://host[:port] and nothing else.
func ValidateAdvertiseURL(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.Hostname() == "" ||
		parsed.User != nil || (parsed.Path != "" && parsed.Path != "/") || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Opaque != "" {
		return errors.New("advertise URL must look like http://HOST:PORT")
	}
	if len(advertisePrefix)+len(strings.TrimSuffix(raw, "/")) > maxApplicationName {
		return fmt.Errorf("advertise URL must be at most %d characters", maxApplicationName-len(advertisePrefix))
	}
	return nil
}

func advertisedName(raw string) string { return advertisePrefix + strings.TrimSuffix(raw, "/") }

func advertisedURL(name string) string {
	raw, ok := strings.CutPrefix(name, advertisePrefix)
	if !ok || ValidateAdvertiseURL(raw) != nil {
		return ""
	}
	return raw
}

func (s *Postgres) advertiseFrom(ctx context.Context) error {
	raw := optionsFrom(ctx).advertise
	if raw == "" {
		return nil
	}
	if err := ValidateAdvertiseURL(raw); err != nil {
		return err
	}
	if s.config.RuntimeParams == nil {
		s.config.RuntimeParams = map[string]string{}
	}
	s.config.RuntimeParams["application_name"] = advertisedName(raw)
	return nil
}
