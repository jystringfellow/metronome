package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/supervise"
)

type repoOwnerApp struct {
	settings map[string]string
	mu       sync.Mutex
	mints    map[string][]map[string]string
	lookups  []string
	noRepos  map[string]bool
}

func (f *repoOwnerApp) minted() map[string][]map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string][]map[string]string{}
	for id, bodies := range f.mints {
		out[id] = slices.Clone(bodies)
	}
	return out
}

func newRepoOwnerApp(t *testing.T, installed map[string]string) *repoOwnerApp {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	fake := &repoOwnerApp{mints: map[string][]map[string]string{}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		switch {
		case len(parts) == 4 && parts[0] == "repos" && parts[3] == "installation":
			fake.lookups = append(fake.lookups, r.URL.Path)
			if id := installed[parts[1]]; id != "" && !fake.noRepos[parts[1]+"/"+parts[2]] {
				fmt.Fprintf(w, `{"id":%s}`, id)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		case len(parts) == 3 && (parts[0] == "orgs" || parts[0] == "users") && parts[2] == "installation":
			fake.lookups = append(fake.lookups, r.URL.Path)
			if id := installed[parts[1]]; id != "" {
				fmt.Fprintf(w, `{"id":%s}`, id)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		case len(parts) == 3 && parts[0] == "app" && parts[1] == "installations":
			fmt.Fprint(w, `{"target_type":"Organization","permissions":{"contents":"write","pull_requests":"write","metadata":"read"}}`)
		case len(parts) == 4 && parts[0] == "app" && parts[3] == "access_tokens" && r.Method == http.MethodPost:
			var body struct {
				Permissions map[string]string `json:"permissions"`
			}
			if r.ContentLength > 0 {
				json.NewDecoder(r.Body).Decode(&body)
			}
			fake.mints[parts[2]] = append(fake.mints[parts[2]], body.Permissions)
			response := map[string]any{"token": "fixture-token-" + parts[2], "expires_at": time.Now().Add(time.Hour)}
			if body.Permissions != nil {
				response["permissions"] = body.Permissions
			}
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(response)
		default:
			t.Errorf("unexpected App request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(server.Close)
	fake.settings = map[string]string{
		"METRONOME_GITHUB_APP_ID":          "1",
		"METRONOME_GITHUB_APP_PRIVATE_KEY": string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})),
		"METRONOME_GITHUB_API_URL":         server.URL,
	}
	return fake
}

type repoOwnerServer struct {
	advances []api.PublisherAdvanceRequest
}

func (s *repoOwnerServer) app(fake *repoOwnerApp, out, errOut io.Writer) app {
	transport := publishHealthTransport(func(req *http.Request) (*http.Response, error) {
		var advance api.PublisherAdvanceRequest
		if req.URL.Path != "/publisher/advance" || json.NewDecoder(req.Body).Decode(&advance) != nil {
			return nil, errors.New("unexpected request " + req.URL.Path)
		}
		s.advances = append(s.advances, advance)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
	})
	return app{
		client: &api.Client{BaseURL: "http://example.com", HTTP: &http.Client{Transport: transport}},
		out:    out, errOut: errOut,
		auth: &appAuth{getenv: func(name string) string { return fake.settings[name] }},
	}
}

const repoOwnerChild = `set -e
test -z "${GH_TOKEN+set}" || exit 11
test -z "${GITHUB_TOKEN+set}" || exit 12
test -z "${GH_TOKEN_STALE+set}" || exit 13
if env | grep -q '^METRONOME_GITHUB_APP_'; then exit 14; fi
printf '%s\n' "$METRONOME_GITHUB_OWNERS" > "$1/owners"
for owner in $(printf '%s' "$METRONOME_GITHUB_OWNERS" | tr ',' ' '); do
  name=GH_TOKEN_$(printf '%s' "$owner" | tr 'a-z-' 'A-Z_')
  eval "printf '%s=%s\n' \"$owner\" \"\$$name\"" >> "$1/tokens"
done
cat > "$1/stdin"
`

func repoOwnerTransitions() []flow.Transition {
	return []flow.Transition{
		{Seq: 1, Ref: "acme/app#1", Transition: "in_review"},
		{Seq: 2, Ref: "EX-2", PR: &flow.TransitionPR{Repo: "globex/site", Number: 2}, Transition: "in_review"},
	}
}

func readLines(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func TestRepoOwnerPublisherGetsOneTokenPerOwner(t *testing.T) {
	t.Setenv("GH_TOKEN", "ambient-token")
	t.Setenv("GH_TOKEN_STALE", "stale-token")
	for _, tc := range []struct {
		permissions string
		readOnly    bool
	}{{"", true}, {"read", true}, {"write", false}} {
		t.Run("permissions="+tc.permissions, func(t *testing.T) {
			fake := newRepoOwnerApp(t, map[string]string{"acme": "11", "globex": "22", "initech": "33"})
			var server repoOwnerServer
			var out, errOut bytes.Buffer
			a := server.app(fake, &out, &errOut)
			dir := t.TempDir()
			batch := api.PublishBatch{Workstream: "default", Publisher: "chat", Transitions: repoOwnerTransitions()}
			_, committed, err := a.publishBatch(t.Context(), "/publisher", batch, "repo", tc.permissions, []string{"sh", "-c", repoOwnerChild, "sh", dir}, publishOptions{})
			if err != nil || !committed {
				t.Fatal(committed, err, errOut.String())
			}
			if got := readLines(t, filepath.Join(dir, "owners")); !reflect.DeepEqual(got, []string{"acme,globex"}) {
				t.Fatalf("owners = %q", got)
			}
			if got := readLines(t, filepath.Join(dir, "tokens")); !reflect.DeepEqual(got, []string{"acme=fixture-token-11", "globex=fixture-token-22"}) {
				t.Fatalf("tokens = %q", got)
			}
			if got := readLines(t, filepath.Join(dir, "stdin")); len(got) != 2 {
				t.Fatalf("child input = %q", got)
			}
			if len(server.advances) != 1 || server.advances[0].Seq != 2 {
				t.Fatalf("advances = %+v", server.advances)
			}
			mints := fake.minted()
			if len(mints) != 2 || mints["33"] != nil {
				t.Fatalf("minted for an owner absent from the round: %v", mints)
			}
			for id, bodies := range mints {
				if len(bodies) != 1 || (bodies[0] != nil) != tc.readOnly {
					t.Fatalf("installation %s minted %v; read-only %t", id, bodies, tc.readOnly)
				}
				for name, level := range bodies[0] {
					if level != "read" {
						t.Fatalf("read-only mint asked for %s:%s", name, level)
					}
				}
			}
			if strings.Contains(out.String()+errOut.String(), "fixture-token") {
				t.Fatal("token leaked into output")
			}
		})
	}
}

func TestRepoOwnerPublisherHoldsTransitionsForMissingInstallation(t *testing.T) {
	fake := newRepoOwnerApp(t, map[string]string{"acme": "11"})
	var server repoOwnerServer
	var out, errOut bytes.Buffer
	a := server.app(fake, &out, &errOut)
	dir := t.TempDir()
	transitions := []flow.Transition{
		{Seq: 4, Ref: "acme/app#1", Transition: "in_review"},
		{Seq: 5, Ref: "initech/site#2", Transition: "in_review"},
		{Seq: 6, Ref: "EX-3", PR: &flow.TransitionPR{Repo: "acme/app", Number: 3}, Transition: "in_review"},
		{Seq: 7, Ref: "EX-4", PR: &flow.TransitionPR{Repo: "initech/docs", Number: 4}, Transition: "in_review"},
	}
	const wantNote = "owner initech: the GitHub App is not installed (install it in the org to publish for initech/site)"
	health := supervise.NewHealth(nil, nil)
	var status supervise.LoopStatus
	supervise.Run(t.Context(), []supervise.Loop{{Name: "publish", Every: time.Hour, Round: func(ctx context.Context) error {
		batch := api.PublishBatch{Workstream: "default", Publisher: "chat", Cursor: 3, Transitions: transitions}
		_, _, err := a.publishBatch(ctx, "/publisher", batch, "repo", "", []string{"sh", "-c", repoOwnerChild, "sh", dir}, publishOptions{})
		return err
	}}}, supervise.Options{Health: health, Wait: func(context.Context, time.Duration) error {
		status = health.Snapshot().Loops[0]
		return errors.New("done")
	}})
	var seqs []int64
	for _, line := range readLines(t, filepath.Join(dir, "stdin")) {
		var transition flow.Transition
		if err := json.Unmarshal([]byte(line), &transition); err != nil {
			t.Fatal(err)
		}
		seqs = append(seqs, transition.Seq)
	}
	if !reflect.DeepEqual(seqs, []int64{4}) {
		t.Fatalf("child must receive only the transitions before the first held one, got %v", seqs)
	}
	if got := readLines(t, filepath.Join(dir, "tokens")); !reflect.DeepEqual(got, []string{"acme=fixture-token-11"}) {
		t.Fatalf("tokens = %q", got)
	}
	if len(server.advances) != 1 || server.advances[0].After != 3 || server.advances[0].Seq != 4 {
		t.Fatalf("cursor must stop before the first held transition: %+v", server.advances)
	}
	wantNotes := []string{wantNote, "owner initech: the GitHub App is not installed (install it in the org to publish for initech/docs)"}
	if status.State != "failing" || !reflect.DeepEqual(status.Notes, wantNotes) || !strings.Contains(status.LastError, wantNote) || !strings.Contains(status.LastError, "3 transition(s) stay pending") {
		t.Fatalf("health = %+v", status)
	}
	if !strings.Contains(errOut.String(), "github app: "+wantNote) {
		t.Fatalf("log = %q", errOut.String())
	}
	encoded, _ := json.Marshal(status)
	if strings.Contains(string(encoded)+out.String()+errOut.String(), "fixture-token") {
		t.Fatal("token leaked into health or logs")
	}
}

func TestRepoOwnerPublisherKeepsAllHeldWhenNoOwnerIsInstalled(t *testing.T) {
	fake := newRepoOwnerApp(t, map[string]string{})
	var server repoOwnerServer
	a := server.app(fake, io.Discard, io.Discard)
	batch := api.PublishBatch{Cursor: 9, Transitions: []flow.Transition{{Seq: 10, Ref: "initech/site#2"}}}
	_, committed, err := a.publishBatch(t.Context(), "/publisher", batch, "repo", "", []string{"sh", "-c", "exit 7"}, publishOptions{})
	if committed || len(server.advances) != 0 || err == nil || !strings.Contains(err.Error(), "install it in the org to publish for initech/site") || !strings.Contains(err.Error(), "cursor at 9") {
		t.Fatal(committed, server.advances, err)
	}
}

func TestFixedOwnerPublisherIgnoresTransitionOwners(t *testing.T) {
	fake := newRepoOwnerApp(t, map[string]string{"acme": "11", "globex": "22"})
	var server repoOwnerServer
	a := server.app(fake, io.Discard, io.Discard)
	child := `test "$GH_TOKEN" = fixture-token-11; test -z "${GH_TOKEN_ACME+set}${GH_TOKEN_GLOBEX+set}${METRONOME_GITHUB_OWNERS+set}"; cat >/dev/null`
	batch := api.PublishBatch{Transitions: repoOwnerTransitions()}
	if _, committed, err := a.publishBatch(t.Context(), "/publisher", batch, "acme", "", []string{"sh", "-c", child}, publishOptions{}); err != nil || !committed {
		t.Fatal(committed, err)
	}
	if mints := fake.minted(); len(mints) != 1 || mints["11"] == nil {
		t.Fatalf("fixed owner minted %v", mints)
	}
}

func TestInferredOwnerPublisherUsesCommandRepo(t *testing.T) {
	fake := newRepoOwnerApp(t, map[string]string{"acme": "11", "globex": "22"})
	var server repoOwnerServer
	a := server.app(fake, io.Discard, io.Discard)
	child := `test "$GH_TOKEN" = fixture-token-22; test -z "${METRONOME_GITHUB_OWNERS+set}"; cat >/dev/null`
	batch := api.PublishBatch{Transitions: repoOwnerTransitions()}
	if _, committed, err := a.publishBatch(t.Context(), "/publisher", batch, "", "", []string{"sh", "-c", child, "sh", "--repo", "globex/site"}, publishOptions{}); err != nil || !committed {
		t.Fatal(committed, err)
	}
}

func TestOwnerlessPublisherGetsNoToken(t *testing.T) {
	t.Setenv("GH_TOKEN", "ambient-token")
	fake := newRepoOwnerApp(t, map[string]string{"acme": "11"})
	var server repoOwnerServer
	a := server.app(fake, io.Discard, io.Discard)
	child := `test -z "${GH_TOKEN+set}${METRONOME_GITHUB_OWNERS+set}"; if env | grep -q '^METRONOME_GITHUB_APP_'; then exit 3; fi; cat >/dev/null`
	batch := api.PublishBatch{Transitions: repoOwnerTransitions()}
	if _, committed, err := a.publishBatch(t.Context(), "/publisher", batch, "", "", []string{"sh", "-c", child}, publishOptions{}); err != nil || !committed {
		t.Fatal(committed, err)
	}
	if mints := fake.minted(); len(mints) != 0 {
		t.Fatalf("ownerless child minted %v", mints)
	}
}

func TestRepoOwnerIntakeReportsMissingOwnerAndStillRuns(t *testing.T) {
	fake := newRepoOwnerApp(t, map[string]string{"acme": "11"})
	board := api.Board{Workstreams: []flow.WorkstreamView{{Name: "default", Repos: []string{"acme/app", "initech/site"}}}}
	transport := publishHealthTransport(func(req *http.Request) (*http.Response, error) {
		data, err := json.Marshal(board)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(data))}, err
	})
	var errOut bytes.Buffer
	a := app{client: &api.Client{BaseURL: "http://example.com", HTTP: &http.Client{Transport: transport}}, out: io.Discard, errOut: &errOut, auth: &appAuth{getenv: func(name string) string { return fake.settings[name] }}}
	child := `test "$GH_TOKEN_ACME" = fixture-token-11; test "$METRONOME_GITHUB_OWNERS" = acme; printf '{"items":[]}'`
	health := supervise.NewHealth(nil, nil)
	var status supervise.LoopStatus
	var roundErr error
	supervise.Run(t.Context(), []supervise.Loop{{Name: "intake", Every: time.Hour, Round: func(ctx context.Context) error {
		_, roundErr = a.readIntake(ctx, "default", "repo", "", []string{"sh", "-c", child}, intakeOptions{})
		return roundErr
	}}}, supervise.Options{Health: health, Wait: func(context.Context, time.Duration) error {
		status = health.Snapshot().Loops[0]
		return errors.New("done")
	}})
	want := []string{"owner initech: the GitHub App is not installed (install it in the org to publish for initech/site)"}
	if roundErr != nil || !reflect.DeepEqual(status.Notes, want) {
		t.Fatalf("intake: %v, health %+v", roundErr, status)
	}
}

func TestRepoOwnerRefusedInLimitModeAtRunTime(t *testing.T) {
	fake := newRepoOwnerApp(t, map[string]string{"acme": "11"})
	fake.settings["METRONOME_GITHUB_APP_INSTALLATION_ID"] = "11"
	var server repoOwnerServer
	a := server.app(fake, io.Discard, io.Discard)
	batch := api.PublishBatch{Transitions: repoOwnerTransitions()}
	_, _, err := a.publishBatch(t.Context(), "/publisher", batch, "repo", "", []string{"sh", "-c", "cat >/dev/null"}, publishOptions{})
	if err == nil || !strings.Contains(err.Error(), "METRONOME_GITHUB_APP_INSTALLATION_ID") || len(server.advances) != 0 {
		t.Fatal(err, server.advances)
	}
}

func TestStoredPublisherRepoOwnerRule(t *testing.T) {
	policy, err := (instance.Config{Commands: []instance.RegisteredCommand{
		{Name: "chat", Kind: "publish", Command: []string{"true"}, GitHubOwner: "repo"},
		{Name: "board", Kind: "publish", Command: []string{"true"}, GitHubOwner: "acme"},
	}}).LoopPolicy(nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := policy.ValidatePublisherOwner("chat", "repo"); err != nil {
		t.Fatal(err)
	}
	if err := policy.ValidatePublisherOwner("chat", "acme"); err == nil {
		t.Fatal("stored publisher chose another owner than the command's repo mode")
	}
	if err := policy.ValidatePublisherOwner("board", "repo"); err == nil {
		t.Fatal("stored publisher switched a fixed-owner command to repo mode")
	}
}

func TestConfigCheckAndServeRefuseRepoOwnerInLimitMode(t *testing.T) {
	clearCheckApp(t)
	clearSecretTestEnv(t)
	setCheckApp(t)
	const message = "github_owner repo requires GitHub App installation discovery"
	for _, tc := range []struct{ fields, path string }{
		{`"workstreams":[{"name":"example","publish":[{"name":"chat","every":"1m","command":["example"],"github_owner":"repo"}]}]`, "workstreams.0.publish.0.github_owner"},
		{`"workstreams":[{"name":"example","intake":{"every":"1m","command":["example"],"github_owner":"repo"}}]`, "workstreams.0.intake.github_owner"},
		{`"workstreams":[{"name":"example","manager":{"every":"1m","command":["example"],"github_owner":"repo"}}]`, "workstreams.0.manager.github_owner"},
		{`"commands":[{"name":"chat","kind":"publish","command":["example"],"github_owner":"repo"}]`, "commands.0.github_owner"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			path := writeCheckFile(t, checkFixture(tc.fields))
			unsetSecretTestEnv(t, "METRONOME_GITHUB_APP_INSTALLATION_ID")
			if code, out, stderr := checkRun(t, path); code != 0 {
				t.Fatalf("discovery mode rejected repo owner: %d %s %s", code, out, stderr)
			}
			t.Setenv("METRONOME_GITHUB_APP_INSTALLATION_ID", "42")
			code, out, stderr := checkRun(t, path)
			if code != 3 || out != "" || !strings.Contains(stderr, tc.path+": ") || !strings.Contains(stderr, message) {
				t.Fatalf("config check exit=%d stdout=%q stderr=%s", code, out, stderr)
			}
			var log bytes.Buffer
			if code := Run(t.Context(), []string{"serve", "--config", path, "--db", "host=example.com"}, io.Discard, &log); code != 2 || !strings.Contains(log.String(), message) {
				t.Fatalf("serve exit=%d: %s", code, log.String())
			}
		})
	}
}

func TestFixedOwnerAllowedInLimitMode(t *testing.T) {
	clearCheckApp(t)
	clearSecretTestEnv(t)
	setCheckApp(t)
	t.Setenv("METRONOME_GITHUB_APP_INSTALLATION_ID", "42")
	path := writeCheckFile(t, checkFixture(`"commands":[{"name":"chat","kind":"publish","command":["example"],"github_owner":"acme"}]`))
	if code, out, stderr := checkRun(t, path); code != 0 {
		t.Fatalf("fixed owner rejected in limit mode: %d %s %s", code, out, stderr)
	}
}

func TestConnectorRefusesRepoOwner(t *testing.T) {
	profile := instance.Connector{Name: "issues", Kind: "github", Instance: "team", Assignee: "pat", Repos: []string{"acme/app"}, GitHubOwner: "repo"}
	if _, err := (instance.Config{Connectors: []instance.Connector{profile}}).LoopPolicy(nil, true); err == nil || !strings.Contains(err.Error(), "not supported for connectors") {
		t.Fatal(err)
	}
}

func TestPublisherListPrintsNotes(t *testing.T) {
	views := []api.PublisherView{
		{StoredPublisher: flow.StoredPublisher{PublisherSpec: flow.PublisherSpec{SourceSpec: flow.SourceSpec{Name: "chat", Command: "chat", Every: "1m"}, Batch: 10, GitHubOwner: "repo"}}, Notes: []string{"owner initech: the GitHub App is not installed (install it in the org to publish for initech/site)"}},
		{StoredPublisher: flow.StoredPublisher{PublisherSpec: flow.PublisherSpec{SourceSpec: flow.SourceSpec{Name: "board", Command: "board", Every: "1m"}, Batch: 10}}},
	}
	transport := publishHealthTransport(func(req *http.Request) (*http.Response, error) {
		data, err := json.Marshal(views)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(data))}, err
	})
	var out bytes.Buffer
	a := app{client: &api.Client{BaseURL: "http://example.com", HTTP: &http.Client{Transport: transport}}, out: &out, errOut: io.Discard}
	if err := a.listLoops(t.Context(), "/v1/workstreams/default/publishers", "publisher", false); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 4 || !strings.HasPrefix(lines[0], "NAME") || lines[3] != "chat: owner initech: the GitHub App is not installed (install it in the org to publish for initech/site)" {
		t.Fatalf("output:\n%s", out.String())
	}
}

func TestRepoOwnerManagerGetsWorkstreamOwnerTokens(t *testing.T) {
	fake := newRepoOwnerApp(t, map[string]string{"acme": "11", "globex": "22"})
	board := api.Board{Workstreams: []flow.WorkstreamView{{Name: "default", Repos: []string{"acme/app", "initech/site"}}}}
	transport := publishHealthTransport(func(req *http.Request) (*http.Response, error) {
		data, err := json.Marshal(board)
		if req.Method != http.MethodGet {
			data = []byte(`{}`)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(data))}, err
	})
	a := app{client: &api.Client{BaseURL: "http://example.com", HTTP: &http.Client{Transport: transport}}, out: io.Discard, errOut: io.Discard, auth: &appAuth{getenv: func(name string) string { return fake.settings[name] }}}
	child := `test "$METRONOME_GITHUB_OWNERS" = acme,globex; test "$GH_TOKEN_ACME" = fixture-token-11; test "$GH_TOKEN_GLOBEX" = fixture-token-22; test -z "${GITHUB_TOKEN+set}${GH_TOKEN+set}"`
	health := supervise.NewHealth(nil, nil)
	var status supervise.LoopStatus
	var roundErr error
	supervise.Run(t.Context(), []supervise.Loop{{Name: "manager", Every: time.Hour, Round: func(ctx context.Context) error {
		roundErr = a.managerOnce(ctx, "default", "repo", "", []string{"sh", "-c", child, "sh", "--repo", "globex/site"}, nil)
		return roundErr
	}}}, supervise.Options{Health: health, Wait: func(context.Context, time.Duration) error {
		status = health.Snapshot().Loops[0]
		return errors.New("done")
	}})
	note := "owner initech: the GitHub App is not installed (install it in the org to publish for initech/site)"
	if roundErr != nil || !reflect.DeepEqual(status.Notes, []string{note}) || status.Summary != note {
		t.Fatalf("manager: %v, health %+v", roundErr, status)
	}
}

func (f *repoOwnerApp) lookedUp() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.lookups)
}

func TestRepoOwnerProjectTargetResolvesOwnerInstallation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		installed map[string]string
		child     string
		notes     []string
	}{
		{"installed", map[string]string{"acme": "11", "globex": "22"}, `test "$METRONOME_GITHUB_OWNERS" = acme,globex; test "$GH_TOKEN_ACME" = fixture-token-11; printf '{"items":[]}'`, nil},
		{"missing", map[string]string{"globex": "22"}, `test "$METRONOME_GITHUB_OWNERS" = globex; test -z "${GH_TOKEN_ACME+set}"; printf '{"items":[]}'`, []string{"owner acme: the GitHub App is not installed (install it in the org to publish for acme)"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := newRepoOwnerApp(t, tc.installed)
			fake.noRepos = map[string]bool{"acme/3": true}
			board := api.Board{Workstreams: []flow.WorkstreamView{{Name: "default", Repos: []string{"globex/site"}}}}
			transport := publishHealthTransport(func(req *http.Request) (*http.Response, error) {
				data, err := json.Marshal(board)
				return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(data))}, err
			})
			a := app{client: &api.Client{BaseURL: "http://example.com", HTTP: &http.Client{Transport: transport}}, out: io.Discard, errOut: io.Discard, auth: &appAuth{getenv: func(name string) string { return fake.settings[name] }}}
			health := supervise.NewHealth(nil, nil)
			var status supervise.LoopStatus
			var roundErr error
			supervise.Run(t.Context(), []supervise.Loop{{Name: "intake", Every: time.Hour, Round: func(ctx context.Context) error {
				_, roundErr = a.readIntake(ctx, "default", "repo", "", []string{"sh", "-c", tc.child, "sh", "--project", "acme/3"}, intakeOptions{})
				return roundErr
			}}}, supervise.Options{Health: health, Wait: func(context.Context, time.Duration) error {
				status = health.Snapshot().Loops[0]
				return errors.New("done")
			}})
			if roundErr != nil || !reflect.DeepEqual(status.Notes, tc.notes) {
				t.Fatalf("intake: %v, health %+v", roundErr, status)
			}
			lookups := fake.lookedUp()
			if slices.Contains(lookups, "/repos/acme/3/installation") || !slices.Contains(lookups, "/orgs/acme/installation") {
				t.Fatalf("project target lookups = %q", lookups)
			}
		})
	}
}

func TestRepoOwnerHeldTransitionReachesHighWaterChildOnceInstalled(t *testing.T) {
	const child = `last=$(cat "$METRONOME_PUBLISHER_STATE")
[ "$last" = null ] && last=0
while IFS= read -r line; do
  seq=$(printf '%s' "$line" | sed 's/.*"seq":\([0-9]*\).*/\1/')
  if [ "$seq" -gt "$last" ]; then echo "$seq" >> "$1/handled"; last=$seq; fi
done
printf '%s' "$last" > "$METRONOME_PUBLISHER_STATE"
`
	installed := map[string]string{"acme": "11"}
	fake := newRepoOwnerApp(t, installed)
	var server repoOwnerServer
	a := server.app(fake, io.Discard, io.Discard)
	dir := t.TempDir()
	transitions := []flow.Transition{
		{Seq: 4, Ref: "acme/app#1", Transition: "in_review"},
		{Seq: 5, Ref: "initech/site#2", Transition: "in_review"},
		{Seq: 6, Ref: "acme/app#3", Transition: "in_review"},
	}
	batch := api.PublishBatch{Cursor: 3, Transitions: transitions}
	if _, _, err := a.publishBatch(t.Context(), "/publisher", batch, "repo", "", []string{"sh", "-c", child, "sh", dir}, publishOptions{}); err == nil {
		t.Fatal("round with a held transition reported success")
	}
	first := server.advances[len(server.advances)-1]
	installed["initech"] = "33"
	a = server.app(newRepoOwnerApp(t, installed), io.Discard, io.Discard)
	pending := slices.DeleteFunc(slices.Clone(transitions), func(transition flow.Transition) bool { return transition.Seq <= first.Seq })
	batch = api.PublishBatch{Cursor: first.Seq, State: first.State, Transitions: pending}
	if _, _, err := a.publishBatch(t.Context(), "/publisher", batch, "repo", "", []string{"sh", "-c", child, "sh", dir}, publishOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := readLines(t, filepath.Join(dir, "handled")); !reflect.DeepEqual(got, []string{"4", "5", "6"}) {
		t.Fatalf("child handled %q", got)
	}
}

func TestRepoOwnerNotesAreBoundedAndReflectEachRound(t *testing.T) {
	fake := newRepoOwnerApp(t, map[string]string{"acme": "11"})
	missing := []string{"initech/a", "initech/b", "initech/c", "initech/d", "initech/e"}
	rounds := []func() (int, api.Board){
		func() (int, api.Board) {
			return 200, api.Board{Workstreams: []flow.WorkstreamView{{Name: "default", Repos: append([]string{"acme/app"}, missing...)}}}
		},
		func() (int, api.Board) {
			return 200, api.Board{Workstreams: []flow.WorkstreamView{{Name: "default", Repos: []string{"acme/app"}}}}
		},
		func() (int, api.Board) {
			return 200, api.Board{Workstreams: []flow.WorkstreamView{{Name: "default", Repos: append([]string{"acme/app"}, missing...)}}}
		},
		func() (int, api.Board) { return 500, api.Board{} },
	}
	var round int
	transport := publishHealthTransport(func(req *http.Request) (*http.Response, error) {
		code, board := rounds[round]()
		data, err := json.Marshal(board)
		if code != 200 {
			data = []byte(`{"error":"down"}`)
		}
		return &http.Response{StatusCode: code, Body: io.NopCloser(bytes.NewReader(data))}, err
	})
	var errOut bytes.Buffer
	a := app{client: &api.Client{BaseURL: "http://example.com", HTTP: &http.Client{Transport: transport}}, out: io.Discard, errOut: &errOut, auth: &appAuth{getenv: func(name string) string { return fake.settings[name] }}}
	const childSummary = "managed 2 items and left the rest for the next round"
	child := `printf '{"summary":"` + childSummary + `","notes":[]}'`
	health := supervise.NewHealth(nil, nil)
	var statuses []supervise.LoopStatus
	supervise.Run(t.Context(), []supervise.Loop{{Name: "manager", Every: time.Hour, Round: func(ctx context.Context) error {
		return a.managerOnce(ctx, "default", "repo", "", []string{"sh", "-c", child}, nil)
	}}}, supervise.Options{Health: health, Wait: func(context.Context, time.Duration) error {
		statuses = append(statuses, health.Snapshot().Loops[0])
		if round++; round == len(rounds) {
			return errors.New("done")
		}
		return nil
	}})
	if len(statuses) != len(rounds) {
		t.Fatalf("ran %d rounds", len(statuses))
	}
	note := func(repo string) string {
		return "owner initech: the GitHub App is not installed (install it in the org to publish for " + repo + ")"
	}
	wantNotes := []string{note("initech/a"), note("initech/b"), note("initech/c"), "the GitHub App is not installed for 2 more target(s); the loop's standard error names each"}
	for _, index := range []int{0, 2} {
		status := statuses[index]
		if !reflect.DeepEqual(status.Notes, wantNotes) {
			t.Fatalf("round %d notes = %q", index+1, status.Notes)
		}
		if !strings.Contains(status.Summary, childSummary) || !strings.HasPrefix(status.Summary, note("initech/a")+" (+3 more in notes); ") {
			t.Fatalf("round %d summary = %q", index+1, status.Summary)
		}
	}
	for _, repo := range missing {
		if !strings.Contains(errOut.String(), "github app: "+note(repo)+"\n") {
			t.Fatalf("stderr does not name %s:\n%s", repo, errOut.String())
		}
	}
	if status := statuses[1]; status.Notes != nil || status.Summary != childSummary {
		t.Fatalf("round without missing owners kept stale notes: %+v", status)
	}
	// A failing round leaves Summary as the last successful round's; only Notes and LastError describe this round.
	if status := statuses[3]; status.Notes != nil || status.State != "failing" || strings.Contains(status.LastError, "not installed") {
		t.Fatalf("round that failed before resolving owners kept stale notes: %+v", status)
	}
}

// publishThroughHealth runs one publish round under loop health and returns its status.
func publishThroughHealth(t *testing.T, a *app, batch api.PublishBatch, child string, dir string) supervise.LoopStatus {
	t.Helper()
	health := supervise.NewHealth(nil, nil)
	var status supervise.LoopStatus
	supervise.Run(t.Context(), []supervise.Loop{{Name: "publish", Every: time.Hour, Round: func(ctx context.Context) error {
		_, _, err := a.publishBatch(ctx, "/publisher", batch, "repo", "", []string{"sh", "-c", child, "sh", dir}, publishOptions{})
		return err
	}}}, supervise.Options{Health: health, Wait: func(context.Context, time.Duration) error {
		status = health.Snapshot().Loops[0]
		return errors.New("done")
	}})
	return status
}

func TestRepoOwnerHeldStatusKeepsCountAndCursorWithManyUninstalledRepos(t *testing.T) {
	fake := newRepoOwnerApp(t, map[string]string{"acme": "11"})
	var server repoOwnerServer
	a := server.app(fake, io.Discard, io.Discard)
	var transitions []flow.Transition
	for i, repo := range []string{"initech/a", "globex/b", "umbrella/c", "hooli/d", "piedpiper/e", "soylent/f", "wayne/g"} {
		transitions = append(transitions, flow.Transition{Seq: int64(10 + i), Ref: repo + "#1", Transition: "in_review"})
	}
	batch := api.PublishBatch{Workstream: "default", Publisher: "chat", Cursor: 9, Transitions: transitions}
	status := publishThroughHealth(t, &a, batch, "exit 7", t.TempDir())
	if status.State != "failing" || utf8.RuneCountInString(status.LastError) > 301 ||
		!strings.Contains(status.LastError, "7 transition(s) stay pending") || !strings.Contains(status.LastError, "cursor at 9") {
		t.Fatalf("last_error = %q", status.LastError)
	}
	if len(status.Notes) != 4 {
		t.Fatalf("notes = %q, want three plus an overflow note", status.Notes)
	}
}

func TestRepoOwnerHoldsOnlyUncoveredRepositoriesOfInstalledOwner(t *testing.T) {
	const child = `last=$(cat "$METRONOME_PUBLISHER_STATE")
[ "$last" = null ] && last=0
while IFS= read -r line; do
  seq=$(printf '%s' "$line" | sed 's/.*"seq":\([0-9]*\).*/\1/')
  if [ "$seq" -gt "$last" ]; then echo "$seq" >> "$1/handled"; last=$seq; fi
done
printf '%s' "$last" > "$METRONOME_PUBLISHER_STATE"
`
	transitions := []flow.Transition{
		{Seq: 4, Ref: "acme/app#1", Transition: "in_review"},
		{Seq: 5, Ref: "acme/private#2", Transition: "in_review"},
		{Seq: 6, Ref: "acme/site#3", Transition: "in_review"},
	}
	fake := newRepoOwnerApp(t, map[string]string{"acme": "11"})
	fake.noRepos = map[string]bool{"acme/private": true}
	var server repoOwnerServer
	a := server.app(fake, io.Discard, io.Discard)
	dir := t.TempDir()
	status := publishThroughHealth(t, &a, api.PublishBatch{Cursor: 3, Transitions: transitions}, child, dir)
	if got := readLines(t, filepath.Join(dir, "handled")); !reflect.DeepEqual(got, []string{"4"}) {
		t.Fatalf("child handled %q, want only the transition before the uncovered repository", got)
	}
	first := server.advances[len(server.advances)-1]
	if first.Seq != 4 {
		t.Fatalf("cursor = %d, want 4", first.Seq)
	}
	if !strings.Contains(status.LastError, "2 transition(s) stay pending") || !strings.Contains(status.LastError, "cursor at 4") ||
		!strings.Contains(status.LastError, "acme/private") || strings.Contains(status.LastError, "acme/site") || strings.Contains(status.LastError, "acme/app") ||
		!reflect.DeepEqual(status.Notes, []string{"owner acme: the GitHub App installation does not cover acme/private (add the repository to the installation to publish for it)"}) {
		t.Fatalf("health = %+v", status)
	}
	// Once the installation covers the repository, the held transition and the one behind it go through.
	a = server.app(newRepoOwnerApp(t, map[string]string{"acme": "11"}), io.Discard, io.Discard)
	pending := transitions[1:]
	batch := api.PublishBatch{Cursor: first.Seq, State: first.State, Transitions: pending}
	if _, _, err := a.publishBatch(t.Context(), "/publisher", batch, "repo", "", []string{"sh", "-c", child, "sh", dir}, publishOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := readLines(t, filepath.Join(dir, "handled")); !reflect.DeepEqual(got, []string{"4", "5", "6"}) {
		t.Fatalf("child handled %q", got)
	}
}

func TestRepoOwnerNotesRepositoriesPastProbeBoundAsNotYetChecked(t *testing.T) {
	fake := newRepoOwnerApp(t, map[string]string{"acme": "11"})
	fake.noRepos = map[string]bool{}
	var transitions []flow.Transition
	for i := range 22 {
		repo := fmt.Sprintf("acme/gone-%02d", i)
		fake.noRepos[repo] = true
		transitions = append(transitions, flow.Transition{Seq: int64(10 + i), Ref: repo + "#1", Transition: "in_review"})
	}
	var server repoOwnerServer
	var errOut bytes.Buffer
	a := server.app(fake, io.Discard, &errOut)
	status := publishThroughHealth(t, &a, api.PublishBatch{Cursor: 9, Transitions: transitions}, "exit 7", t.TempDir())
	if !strings.HasPrefix(status.LastError, "22 transition(s) stay pending; cursor at 9") {
		t.Fatalf("last_error = %q", status.LastError)
	}
	uncovered := "github app: owner acme: the GitHub App installation does not cover acme/gone-19 (add the repository to the installation to publish for it)\n"
	if !strings.Contains(errOut.String(), uncovered) {
		t.Fatalf("checked repository lacks the uncovered note:\n%s", errOut.String())
	}
	for _, repo := range []string{"acme/gone-20", "acme/gone-21"} {
		want := "github app: owner acme: " + repo + " is not yet checked against the GitHub App installation (it is checked in a later round; no action needed)\n"
		if !strings.Contains(errOut.String(), want) || strings.Contains(errOut.String(), "does not cover "+repo) {
			t.Fatalf("repository past the probe bound %s not noted as unchecked:\n%s", repo, errOut.String())
		}
	}
}
