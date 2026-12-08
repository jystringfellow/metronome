package instance

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/jystringfellow/metronome/internal/api"
	"github.com/jystringfellow/metronome/internal/flow"
	"github.com/jystringfellow/metronome/internal/github"
	"github.com/jystringfellow/metronome/internal/store"
)

func TestRepoRenameStoredTargetsAuthorization(t *testing.T) {
	for _, mode := range []string{"repo", "project", "comment", "project-comment"} {
		t.Run(mode, func(t *testing.T) {
			registry := func(repo, owner string) *LoopRegistry {
				t.Helper()
				cfg, err := Decode([]byte(`{"version":1,"connectors":[{"name":"issues","kind":"github","instance":"hosted","assignee":"pat","claim_login":"example-app[bot]","publish":true,"repos":["` + repo + `"],"github_owner":"` + owner + `","projects":["` + owner + `/3"]}]}`))
				if err != nil {
					t.Fatal(err)
				}
				policy, err := cfg.LoopPolicy(nil, true)
				if err != nil {
					t.Fatal(err)
				}
				return policy
			}
			old := registry("acme/app", "acme")
			params := map[string]string{"repo": "acme/app", "owner": "pat"}
			if strings.Contains(mode, "project") {
				params["project"] = "acme/3"
				params["rank_field"] = "Rank"
			}
			if strings.Contains(mode, "comment") {
				params["comment_claims"] = "write"
			}
			cfg := flow.DefaultConfig()
			cfg.Operators = []string{"operator"}
			cfg.Loops = old
			storage := store.NewMemory()
			eng, err := flow.NewEngine(t.Context(), cfg, storage, nil)
			if err != nil {
				t.Fatal(err)
			}
			ok := func(_ flow.Result, err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			ok(eng.AddSource(t.Context(), "operator", "", "default", flow.SourceSpec{Name: "incoming", Command: "issues", Params: params}))
			var before flow.StoredSource
			eng.View(func(st *flow.State) { before = *st.Workstreams["default"].Sources["incoming"] })
			client := api.Client{BaseURL: "http://example.com", Actor: "operator", HTTP: api.LocalHTTP(api.Handler(eng))}
			if err := client.Post(t.Context(), "/v1/repos/rename", "transfer", api.RepoRenameRequest{From: "acme/app", To: "beta/newapp"}, nil); err != nil {
				t.Fatal(err)
			}
			var source flow.StoredSource
			eng.View(func(st *flow.State) { source = *st.Workstreams["default"].Sources["incoming"] })
			if source.Revision <= before.Revision || source.Params["repo"] != "beta/newapp" || source.Target != strings.ReplaceAll(before.Target, "acme/app", "beta/newapp") || source.PublishTarget != strings.ReplaceAll(before.PublishTarget, "acme/app", "beta/newapp") {
				t.Fatal(before, source)
			}
			if _, err := old.ResolveSource("default", source.Name, source.Command, source.Params); err == nil || !strings.Contains(err.Error(), "not allowed") {
				t.Fatal("unupdated allowlist authorized transfer", err)
			}
			if _, _, err := old.SourceTarget("default", source.Name, source.Command, source.Params); err == nil {
				t.Fatal("SourceTarget broadened authorization")
			}
			if got := old.SourceStateMap("default", source); got.Fallback != nil {
				t.Fatal(got)
			}
			if _, err := old.ResolveSource("default", source.Name, source.Command, params); err != nil {
				t.Fatal(err)
			}
			updated := registry("beta/newapp", "beta")
			cfg.Loops = updated
			eng, err = flow.NewEngine(t.Context(), cfg, storage, nil)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(mode, "project") {
				if _, err := updated.ResolveSource("default", source.Name, source.Command, source.Params); err == nil {
					t.Fatal("old project remained authorized")
				}
				params = maps.Clone(source.Params)
				params["project"] = "beta/3"
				ok(eng.SetSource(t.Context(), "operator", "", "default", source.Name, flow.SourcePatch{Params: &params}))
			}
			eng.View(func(st *flow.State) { source = *st.Workstreams["default"].Sources["incoming"] })
			resolved, err := updated.ResolveSource("default", source.Name, source.Command, source.Params)
			if err != nil || resolved.Target != source.Target || resolved.PublishTarget != source.PublishTarget || resolved.Intake.GitHubOwner != "beta" || !slices.Contains(resolved.Intake.Command, "--repo=beta/newapp") {
				t.Fatal(resolved, err)
			}
			target, publish, err := updated.SourceTarget("default", source.Name, source.Command, source.Params)
			if err != nil || target != source.Target || publish != source.PublishTarget {
				t.Fatal(target, publish, err)
			}
			mapping := updated.SourceStateMap("default", source).Fallback
			switch {
			case strings.Contains(mode, "comment"):
				if mapping == nil || len(mapping) != 0 || resolved.PublishRepo != "beta/newapp" {
					t.Fatal(mapping, resolved)
				}
			case mode == "project":
				if !maps.Equal(mapping, github.DefaultMapping()) || resolved.PublishRepo != "beta/newapp" {
					t.Fatal(mapping, resolved)
				}
			default:
				if mapping != nil || source.Paired {
					t.Fatal(mapping, source)
				}
			}
			for _, repo := range []string{"BETA/NewApp", "acme/newapp", "beta/newapp-extra", "other/newapp"} {
				p := maps.Clone(source.Params)
				p["repo"] = repo
				_, err := updated.ResolveSource("default", source.Name, source.Command, p)
				if (err == nil) != (repo == "BETA/NewApp") {
					t.Fatal(repo, err)
				}
			}
		})
	}
}
