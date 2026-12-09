package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/jystringfellow/metronome/internal/buildinfo"
)

var versionTimeout = 10 * time.Second

var cliBuild = buildinfo.Get

type versionResult struct {
	CLI         buildinfo.Info  `json:"cli"`
	ServerURL   string          `json:"server_url"`
	Server      *buildinfo.Info `json:"server"`
	ServerError string          `json:"server_error"`
}

func (a *app) version(ctx context.Context, args []string) error {
	flags := newFlags("version")
	asJSON := flags.Bool("json", false, "")
	if err := parse(flags, args, 0); err != nil {
		return err
	}
	result := versionResult{CLI: cliBuild()}
	server, err := url.Parse(a.client.BaseURL)
	switch {
	case err != nil:
		result.ServerError = "invalid server URL"
	case server.User != nil:
		return usagef("--server must not contain credentials")
	case (server.Scheme != "http" && server.Scheme != "https") || server.Hostname() == "":
		result.ServerError = "server URL must be http or https"
	default:
		server.RawQuery, server.Fragment, server.RawFragment, server.ForceQuery = "", "", "", false
		result.ServerURL = server.String()
		result.Server, result.ServerError = probeBuild(ctx, server.JoinPath("healthz").String())
	}
	if result.Server != nil {
		if warning := versionSkew(result.CLI.Version, result.Server.Version); warning != "" {
			fmt.Fprintln(a.errOut, warning)
		}
	}
	if *asJSON {
		return writeJSON(a.out, result)
	}
	if _, err := fmt.Fprintf(a.out, "cli:     %s\n", formatBuild(result.CLI)); err != nil {
		return err
	}
	if result.Server == nil {
		_, err := fmt.Fprintf(a.out, "server:  %s unavailable: %s\n", result.ServerURL, result.ServerError)
		return err
	}
	_, err = fmt.Fprintf(a.out, "server:  %s %s\n", result.ServerURL, formatBuild(*result.Server))
	return err
}

func probeBuild(ctx context.Context, endpoint string) (*buildinfo.Info, string) {
	client := &http.Client{
		Timeout:       versionTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, "invalid server URL"
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		if os.IsTimeout(err) {
			return nil, "server request timed out"
		}
		return nil, "server request failed"
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Sprintf("unexpected HTTP %d", resp.StatusCode)
	}
	const maxBody = 64 << 10
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return nil, "could not read server response"
	}
	if len(data) > maxBody {
		return nil, "server response is too large"
	}
	var body struct {
		Status   string          `json:"status"`
		Version  string          `json:"version"`
		Commit   string          `json:"commit"`
		Modified json.RawMessage `json:"modified"`
	}
	if json.Unmarshal(data, &body) != nil {
		return nil, "response is not a valid JSON health body"
	}
	if body.Status != "ok" {
		return nil, "response is not a Metronome health body"
	}
	if body.Version == "" {
		return &buildinfo.Info{Version: "unknown"}, ""
	}
	for _, value := range []string{body.Version, body.Commit} {
		if len(value) > 256 || strings.IndexFunc(value, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
			return nil, "response contains invalid build fields"
		}
	}
	info := &buildinfo.Info{Version: body.Version, Commit: body.Commit}
	switch string(body.Modified) {
	case "true":
		info.Modified = new(true)
	case "false":
		info.Modified = new(false)
	}
	return info, ""
}

func formatBuild(info buildinfo.Info) string {
	commit, modified := info.Commit, "unknown"
	if commit == "" {
		commit = "none"
	}
	if info.Modified != nil {
		modified = fmt.Sprint(*info.Modified)
	}
	return fmt.Sprintf("version %s commit %s modified %s", info.Version, commit, modified)
}

func releaseVersion(version string) (major, minor int, ok bool) {
	core, _, _ := strings.Cut(strings.TrimPrefix(version, "v"), "+")
	core, _, _ = strings.Cut(core, "-")
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return 0, 0, false
	}
	var numbers [3]int
	for i, part := range parts {
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 || part == "" || (len(part) > 1 && part[0] == '0') {
			return 0, 0, false
		}
		numbers[i] = n
	}
	return numbers[0], numbers[1], true
}

// versionSkew is empty when either version is not a release version such as devel.
func versionSkew(cli, server string) string {
	cliMajor, cliMinor, cliOK := releaseVersion(cli)
	serverMajor, serverMinor, serverOK := releaseVersion(server)
	if !cliOK || !serverOK || (cliMajor == serverMajor && cliMinor == serverMinor) {
		return ""
	}
	return fmt.Sprintf("warning: this CLI is %s but the server is %s; install the CLI version that matches the server", cli, server)
}
