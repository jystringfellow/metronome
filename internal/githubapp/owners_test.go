package githubapp

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type ownerMint struct {
	installation string
	permissions  map[string]string
}

func ownerFixture(t *testing.T, installed map[string]string) (*Source, func() []ownerMint, func() []string) {
	t.Helper()
	_, vars := fixture(t)
	delete(vars, prefix+"INSTALLATION_ID")
	var mu sync.Mutex
	var mints []ownerMint
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		paths = append(paths, r.URL.Path)
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		switch {
		case len(parts) == 4 && parts[0] == "repos" && parts[3] == "installation":
			if id := installed[parts[1]]; id != "" {
				fmt.Fprintf(w, `{"id":%s}`, id)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		case len(parts) == 3 && parts[0] == "app" && parts[1] == "installations":
			fmt.Fprint(w, `{"target_type":"Organization","permissions":{"contents":"write","pull_requests":"write","issues":"write","metadata":"read"}}`)
		case len(parts) == 4 && parts[0] == "app" && parts[3] == "access_tokens":
			var body struct {
				Permissions map[string]string `json:"permissions"`
			}
			if r.ContentLength > 0 {
				json.NewDecoder(r.Body).Decode(&body)
			}
			mints = append(mints, ownerMint{parts[2], body.Permissions})
			response := map[string]any{"token": "fixture-installation-" + parts[2], "expires_at": time.Now().Add(time.Hour)}
			if body.Permissions != nil {
				response["permissions"] = body.Permissions
			}
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(response)
		default:
			t.Errorf("unexpected App request %s", r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(server.Close)
	vars["METRONOME_GITHUB_API_URL"] = server.URL
	source := loadFixture(t, vars)
	return source, func() []ownerMint {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(mints)
		}, func() []string {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(paths)
		}
}

func envValue(env []string, name string) (string, bool) {
	for _, entry := range env {
		if key, value, ok := strings.Cut(entry, "="); ok && key == name {
			return value, true
		}
	}
	return "", false
}

func TestEnvironForOwnersMintsOneTokenPerOwner(t *testing.T) {
	source, mints, _ := ownerFixture(t, map[string]string{"acme": "11", "my-org": "22"})
	base := []string{"PATH=/bin", "GH_TOKEN=ambient", "GITHUB_TOKEN=ambient", "GH_TOKEN_STALE=old", "METRONOME_GITHUB_OWNERS=stale", prefix + "PRIVATE_KEY=key"}
	env, missing, err := source.EnvironForOwners(t.Context(), []string{"acme/app", "My-Org/site", "acme/other"}, ReadOnly, base)
	if err != nil || len(missing) != 0 {
		t.Fatal(missing, err)
	}
	want := []string{"PATH=/bin", "GH_TOKEN_ACME=fixture-installation-11", "GH_TOKEN_MY_ORG=fixture-installation-22", "METRONOME_GITHUB_OWNERS=acme,my-org"}
	if !reflect.DeepEqual(env, want) {
		t.Fatalf("env = %q", env)
	}
	got := mints()
	if len(got) != 2 {
		t.Fatalf("mints = %+v", got)
	}
	for _, mint := range got {
		for name, level := range mint.permissions {
			if level != "read" || !slices.Contains(readPermissions, name) {
				t.Fatalf("read-only mint asked for %s:%s", name, level)
			}
		}
		if len(mint.permissions) == 0 {
			t.Fatal("read-only mint sent no permissions")
		}
	}
}

func TestEnvironForOwnersWriteUsesFullGrant(t *testing.T) {
	source, mints, _ := ownerFixture(t, map[string]string{"acme": "11"})
	env, _, err := source.EnvironForOwners(t.Context(), []string{"acme/app"}, Full, nil)
	if err != nil {
		t.Fatal(err)
	}
	if token, _ := envValue(env, "GH_TOKEN_ACME"); token != "fixture-installation-11" {
		t.Fatal(env)
	}
	if got := mints(); len(got) != 1 || got[0].permissions != nil {
		t.Fatalf("write mint = %+v", got)
	}
}

func TestEnvironForOwnersReportsMissingOwnerAndMintsOnlyRoundOwners(t *testing.T) {
	source, mints, paths := ownerFixture(t, map[string]string{"acme": "11", "globex": "33"})
	env, missing, err := source.EnvironForOwners(t.Context(), []string{"acme/app", "initech/site", "initech/docs"}, ReadOnly, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(missing, []string{"initech"}) {
		t.Fatalf("missing = %v", missing)
	}
	if owners, _ := envValue(env, OwnersVar); owners != "acme" {
		t.Fatalf("owners = %q", owners)
	}
	if _, ok := envValue(env, "GH_TOKEN_INITECH"); ok {
		t.Fatal("missing owner received a token")
	}
	for _, mint := range mints() {
		if mint.installation != "11" {
			t.Fatalf("minted for an owner absent from the round: %+v", mint)
		}
	}
	for _, path := range paths() {
		if strings.Contains(path, "globex") {
			t.Fatalf("looked up an owner absent from the round: %s", path)
		}
	}
}

func TestEnvironForOwnersBoundsProbesForMissingOwner(t *testing.T) {
	source, mints, paths := ownerFixture(t, map[string]string{"acme": "11"})
	targets := []string{"acme/app"}
	for i := range 50 {
		targets = append(targets, fmt.Sprintf("initech/repo-%d", i))
	}
	probes := func() int {
		count := 0
		for _, path := range paths() {
			if strings.HasPrefix(path, "/repos/initech/") {
				count++
			}
		}
		return count
	}
	for round := range 2 {
		env, missing, err := source.EnvironForOwners(t.Context(), targets, ReadOnly, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(missing, []string{"initech"}) {
			t.Fatalf("round %d missing = %v", round, missing)
		}
		if token, _ := envValue(env, "GH_TOKEN_ACME"); token != "fixture-installation-11" {
			t.Fatalf("round %d env = %q", round, env)
		}
		if got := probes(); got != maxOwnerProbes {
			t.Fatalf("round %d: %d installation lookups for the missing owner, want %d", round, got, maxOwnerProbes)
		}
	}
	if got := mints(); len(got) != 1 || got[0].installation != "11" {
		t.Fatalf("mints = %+v", got)
	}
}

func TestEnvironForOwnersRefusesLimitMode(t *testing.T) {
	_, vars := fixture(t)
	source := loadFixture(t, vars)
	if _, _, err := source.EnvironForOwners(t.Context(), []string{"acme/app"}, ReadOnly, nil); err == nil || !strings.Contains(err.Error(), prefix+"INSTALLATION_ID") {
		t.Fatal(err)
	}
}

func TestOwnerTokenVar(t *testing.T) {
	for owner, want := range map[string]string{"acme": "GH_TOKEN_ACME", "My-Org": "GH_TOKEN_MY_ORG", "a1-b2": "GH_TOKEN_A1_B2"} {
		if got := OwnerTokenVar(owner); got != want {
			t.Errorf("%s -> %s, want %s", owner, got, want)
		}
	}
	if !IsRepoOwner("repo") || !IsRepoOwner("Repo") || IsRepoOwner("acme") || IsRepoOwner("") {
		t.Fatal("IsRepoOwner")
	}
}
