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

// ownerFixture serves installations by owner; uncovered names owner/repo targets the
// installation does not cover, as with a selected-repositories installation.
func ownerFixture(t *testing.T, installed map[string]string, uncovered ...string) (*Source, func() []ownerMint, func() []string) {
	t.Helper()
	return ownerFixtureStatus(t, installed, nil, uncovered...)
}

// ownerFixtureStatus also answers the repository installation lookup for each target
// in statuses with that status, as GitHub answers 301 for a renamed repository.
func ownerFixtureStatus(t *testing.T, installed map[string]string, statuses map[string]int, uncovered ...string) (*Source, func() []ownerMint, func() []string) {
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
			if status := statuses[parts[1]+"/"+parts[2]]; status != 0 {
				if status/100 == 3 {
					w.Header().Set("Location", "/repositories/42/installation")
				}
				w.WriteHeader(status)
				return
			}
			if id := installed[parts[1]]; id != "" && !slices.Contains(uncovered, parts[1]+"/"+parts[2]) {
				fmt.Fprintf(w, `{"id":%s}`, id)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		case len(parts) == 3 && (parts[0] == "orgs" || parts[0] == "users") && parts[2] == "installation":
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
	env, missing, _, err := source.EnvironForOwners(t.Context(), []string{"acme/app", "My-Org/site", "acme/other"}, ReadOnly, base)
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
	env, _, _, err := source.EnvironForOwners(t.Context(), []string{"acme/app"}, Full, nil)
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
	env, missing, _, err := source.EnvironForOwners(t.Context(), []string{"acme/app", "initech/site", "initech/docs"}, ReadOnly, nil)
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

func TestEnvironForOwnersBoundsLookupsForMissingOwner(t *testing.T) {
	source, mints, paths := ownerFixture(t, map[string]string{"acme": "11"})
	targets := []string{"acme/app"}
	for i := range 50 {
		targets = append(targets, fmt.Sprintf("initech/repo-%d", i))
	}
	initechLookups := func() int {
		count := 0
		for _, path := range paths() {
			if strings.HasPrefix(path, "/repos/initech/") || strings.HasPrefix(path, "/orgs/initech/") || strings.HasPrefix(path, "/users/initech/") {
				count++
			}
		}
		return count
	}
	for round := range 2 {
		env, missing, _, err := source.EnvironForOwners(t.Context(), targets, ReadOnly, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(missing, []string{"initech"}) {
			t.Fatalf("round %d missing = %v", round, missing)
		}
		if token, _ := envValue(env, "GH_TOKEN_ACME"); token != "fixture-installation-11" {
			t.Fatalf("round %d env = %q", round, env)
		}
		// One organisation lookup and one user lookup, remembered for the next round.
		if got := initechLookups(); got != 2 {
			t.Fatalf("round %d: %d installation lookups for the missing owner, want 2", round, got)
		}
	}
	if got := mints(); len(got) != 1 || got[0].installation != "11" {
		t.Fatalf("mints = %+v", got)
	}
}

func TestEnvironForOwnersGrantsTokenWhenFirstRepositoriesAreUncovered(t *testing.T) {
	var uncovered []string
	var targets []string
	for i := range maxRepoProbes + 5 {
		uncovered = append(uncovered, fmt.Sprintf("acme/gone-%d", i))
		targets = append(targets, uncovered[i])
	}
	targets = append(targets, "acme/app", "acme/site")
	source, _, paths := ownerFixture(t, map[string]string{"acme": "11"}, uncovered...)
	env, missing, _, err := source.EnvironForOwners(t.Context(), targets, ReadOnly, nil)
	if err != nil {
		t.Fatal(err)
	}
	if token, _ := envValue(env, "GH_TOKEN_ACME"); token != "fixture-installation-11" {
		t.Fatalf("owner with covered repositories got no token: %q", env)
	}
	if slices.Contains(missing, "acme") {
		t.Fatalf("installed owner reported missing: %v", missing)
	}
	for _, repo := range uncovered[:maxRepoProbes] {
		if !slices.Contains(missing, repo) {
			t.Fatalf("uncovered repository %s not reported: %v", repo, missing)
		}
	}
	// Repositories past the probe bound are held for that call only; later calls check them,
	// so the covered ones behind the uncovered head are released.
	for range 2 {
		_, missing, _, err = source.EnvironForOwners(t.Context(), targets, ReadOnly, nil)
		if err != nil {
			t.Fatal(err)
		}
	}
	if !reflect.DeepEqual(missing, uncovered) {
		t.Fatalf("missing = %v, want exactly the uncovered repositories", missing)
	}
	count := 0
	for _, path := range paths() {
		if strings.HasPrefix(path, "/repos/acme/") {
			count++
		}
	}
	if count != len(targets) {
		t.Fatalf("%d repository lookups over three calls, want one per target (%d)", count, len(targets))
	}
}

func TestEnvironForOwnersHoldsOnlyUncoveredRepositoriesAfterOne(t *testing.T) {
	source, _, _ := ownerFixture(t, map[string]string{"acme": "11"}, "acme/private")
	targets := []string{"acme/app", "acme/private", "acme/site", "ACME/Private"}
	env, missing, _, err := source.EnvironForOwners(t.Context(), targets, ReadOnly, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(missing, []string{"acme/private"}) {
		t.Fatalf("missing = %v", missing)
	}
	if owners, _ := envValue(env, OwnersVar); owners != "acme" {
		t.Fatalf("owners = %q", owners)
	}
}

func TestEnvironForOwnersRefusesLimitMode(t *testing.T) {
	_, vars := fixture(t)
	source := loadFixture(t, vars)
	if _, _, _, err := source.EnvironForOwners(t.Context(), []string{"acme/app"}, ReadOnly, nil); err == nil || !strings.Contains(err.Error(), prefix+"INSTALLATION_ID") {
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

func TestEnvironForOwnersTreatsRedirectedRepositoryAsUncovered(t *testing.T) {
	for _, status := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			source, _, paths := ownerFixtureStatus(t, map[string]string{"acme": "11"}, map[string]int{"acme/renamed": status})
			targets := []string{"acme/renamed", "acme/app"}
			for range 2 {
				env, missing, unchecked, err := source.EnvironForOwners(t.Context(), targets, ReadOnly, nil)
				if err != nil {
					t.Fatal(err)
				}
				if token, _ := envValue(env, "GH_TOKEN_ACME"); token != "fixture-installation-11" {
					t.Fatalf("owner got no token: %q", env)
				}
				if !reflect.DeepEqual(missing, []string{"acme/renamed"}) || unchecked != nil {
					t.Fatalf("missing = %v, unchecked = %v", missing, unchecked)
				}
			}
			probes := 0
			for _, path := range paths() {
				if path == "/repos/acme/renamed/installation" {
					probes++
				}
			}
			if probes != 1 {
				t.Fatalf("redirected repository probed %d times over two calls, want once and cached", probes)
			}
		})
	}
}

func TestEnvironForOwnersFailsOnUnexpectedRepositoryStatus(t *testing.T) {
	source, _, _ := ownerFixtureStatus(t, map[string]string{"acme": "11"}, map[string]int{"acme/app": http.StatusForbidden})
	if _, _, _, err := source.EnvironForOwners(t.Context(), []string{"acme/app"}, ReadOnly, nil); err == nil || !strings.Contains(err.Error(), "HTTP 403") {
		t.Fatalf("err = %v, want the 403", err)
	}
}

func TestEnvironForOwnersNamesRepositoriesPastProbeBoundUnchecked(t *testing.T) {
	var targets []string
	for i := range maxRepoProbes + 2 {
		targets = append(targets, fmt.Sprintf("acme/gone-%d", i))
	}
	source, _, _ := ownerFixture(t, map[string]string{"acme": "11"}, targets...)
	_, missing, unchecked, err := source.EnvironForOwners(t.Context(), targets, ReadOnly, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(missing, targets) {
		t.Fatalf("missing = %v, want every target held this call", missing)
	}
	if !reflect.DeepEqual(unchecked, targets[maxRepoProbes:]) {
		t.Fatalf("unchecked = %v, want %v", unchecked, targets[maxRepoProbes:])
	}
	_, _, unchecked, err = source.EnvironForOwners(t.Context(), targets, ReadOnly, nil)
	if err != nil || unchecked != nil {
		t.Fatalf("second call unchecked = %v, err = %v", unchecked, err)
	}
}
