package store

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strings"
)

// advertisePrefix marks a PostgreSQL application_name as a metronome writer
// address. The writer sets it on the connection that holds the writer lock, so
// the advertisement lives and dies with the lock and needs no schema change.
const advertisePrefix = "mtr-writer="

// compactAdvertisePrefix marks the same address when advertisePrefix would
// push it past maxApplicationName, such as a full-width bracketed IPv6 host.
const compactAdvertisePrefix = "mtr-w="

// maxApplicationName is PostgreSQL's NAMEDATALEN-1: longer names are truncated.
const maxApplicationName = 63

const maxAdvertiseURL = maxApplicationName - len(compactAdvertisePrefix)

type storeOptions struct {
	advertise string
	global    globalAdvertise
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

// globalAdvertise is the operator's opt-in to global-unicast IP literals. With
// prefixes set, only global addresses inside one of them are accepted.
type globalAdvertise struct {
	allowed  bool
	prefixes []netip.Prefix
}

func (g globalAdvertise) accepts(ip netip.Addr) bool {
	if !g.allowed || !ip.IsGlobalUnicast() {
		return false
	}
	if len(g.prefixes) == 0 {
		return true
	}
	for _, prefix := range g.prefixes {
		if prefix.Contains(ip) {
			return true
		}
	}
	return false
}

// WithGlobalAdvertise lets a writer or standby opened with the returned context
// advertise and forward to global-unicast IP literals, for clusters whose pod
// IPs are neither private nor shared. Link-local, multicast and unspecified
// addresses stay refused.
func WithGlobalAdvertise(ctx context.Context) context.Context {
	return WithGlobalAdvertiseCIDRs(ctx, nil)
}

// WithGlobalAdvertiseCIDRs is WithGlobalAdvertise limited to global-unicast
// addresses inside prefixes; no prefixes accepts any global-unicast address.
func WithGlobalAdvertiseCIDRs(ctx context.Context, prefixes []netip.Prefix) context.Context {
	options := optionsFrom(ctx)
	options.global = globalAdvertise{allowed: true, prefixes: slices.Clone(prefixes)}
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

var sharedAddressSpace = netip.MustParsePrefix("100.64.0.0/10")

// clusterHost reports whether host is an address a standby may forward
// credentials to: a loopback, private or shared (CGNAT) IP literal, or an
// in-cluster service name. Advertisements are not authenticated, so public
// addresses and arbitrary DNS names are refused. Link-local addresses are
// refused too: a pod IP is never link-local, and 169.254.169.254 is the cloud
// metadata endpoint.
func clusterHost(host string, global globalAdvertise) bool {
	if ip, err := netip.ParseAddr(host); err == nil {
		ip = ip.Unmap()
		return ip.IsLoopback() || ip.IsPrivate() || sharedAddressSpace.Contains(ip) || global.accepts(ip)
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	return host == "localhost" || strings.HasSuffix(host, ".svc") || strings.HasSuffix(host, ".cluster.local")
}

// ValidateAdvertiseURL accepts scheme://host[:port] and nothing else, where
// host is a private IP literal or an in-cluster (.svc, .cluster.local) name.
func ValidateAdvertiseURL(raw string) error { return validateAdvertiseURL(raw, globalAdvertise{}) }

// ValidateAdvertiseURLGlobal is ValidateAdvertiseURL for an operator who
// allowed global-unicast pod IPs.
func ValidateAdvertiseURLGlobal(raw string) error {
	return ValidateAdvertiseURLGlobalCIDRs(raw, nil)
}

// ValidateAdvertiseURLGlobalCIDRs is ValidateAdvertiseURLGlobal limited to
// global-unicast addresses inside prefixes, when any are given.
func ValidateAdvertiseURLGlobalCIDRs(raw string, prefixes []netip.Prefix) error {
	return validateAdvertiseURL(raw, globalAdvertise{allowed: true, prefixes: prefixes})
}

// ParseAdvertiseCIDR parses one prefix for WithGlobalAdvertiseCIDRs.
func ParseAdvertiseCIDR(raw string) (netip.Prefix, error) {
	prefix, err := netip.ParsePrefix(strings.TrimSpace(raw))
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("invalid CIDR %q", raw)
	}
	if prefix.Addr().Is4In6() {
		return netip.Prefix{}, fmt.Errorf("CIDR %q must be written as IPv4", raw)
	}
	return prefix.Masked(), nil
}

func validateAdvertiseURL(raw string, global globalAdvertise) error {
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.Hostname() == "" ||
		parsed.User != nil || (parsed.Path != "" && parsed.Path != "/") || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Opaque != "" ||
		strings.ContainsAny(raw, " \t") {
		return errors.New("advertise URL must look like http://HOST:PORT")
	}
	if !clusterHost(parsed.Hostname(), global) {
		if global.allowed && len(global.prefixes) != 0 {
			return errors.New("advertise URL host must be a loopback, private (10/8, 172.16/12, 192.168/16, fc00::/7) or shared (100.64/10) IP address, an in-cluster .svc/.cluster.local name, or a global-unicast IP address inside --advertise-allow-global-cidr")
		}
		return errors.New("advertise URL host must be a loopback, private (10/8, 172.16/12, 192.168/16, fc00::/7) or shared (100.64/10) IP address, or an in-cluster .svc/.cluster.local name; pods with public IP addresses need --advertise-allow-global")
	}
	if len(strings.TrimSuffix(raw, "/")) > maxAdvertiseURL {
		return fmt.Errorf("advertise URL must be at most %d characters", maxAdvertiseURL)
	}
	return nil
}

// advertisedName builds the application_name for a writer that advertises raw.
// A non-empty operator application_name is kept after a space, truncated so the
// whole name fits PostgreSQL's limit; the URL itself never contains a space.
func advertisedName(raw, operator string) string {
	name := advertisePrefix + strings.TrimSuffix(raw, "/")
	if len(name) > maxApplicationName {
		name = compactAdvertisePrefix + strings.TrimSuffix(raw, "/")
	}
	if operator == "" || strings.HasPrefix(operator, advertisePrefix) || strings.HasPrefix(operator, compactAdvertisePrefix) {
		return name
	}
	if room := maxApplicationName - len(name) - 1; room > 0 {
		name += " " + strings.ToValidUTF8(operator[:min(room, len(operator))], "")
	}
	return name
}

// advertisedURL extracts a writer address from a lock holder's
// application_name, or "" when it does not carry an acceptable one.
func advertisedURL(name string) string { return advertisedURLFor(name, globalAdvertise{}) }

func advertisedURLFor(name string, global globalAdvertise) string {
	raw, ok := strings.CutPrefix(name, advertisePrefix)
	if !ok {
		if raw, ok = strings.CutPrefix(name, compactAdvertisePrefix); !ok {
			return ""
		}
	}
	raw, _, _ = strings.Cut(raw, " ")
	if validateAdvertiseURL(raw, global) != nil {
		return ""
	}
	return raw
}

func (s *Postgres) advertiseFrom(ctx context.Context) error {
	options := optionsFrom(ctx)
	raw := options.advertise
	if raw == "" {
		return nil
	}
	if err := validateAdvertiseURL(raw, options.global); err != nil {
		return err
	}
	if s.config.RuntimeParams == nil {
		s.config.RuntimeParams = map[string]string{}
	}
	s.config.RuntimeParams["application_name"] = advertisedName(raw, s.config.RuntimeParams["application_name"])
	return nil
}
