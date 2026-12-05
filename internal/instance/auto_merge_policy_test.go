package instance

import (
	"slices"
	"testing"

	"github.com/jystringfellow/metronome/internal/validation"
)

func TestAutoMergePolicyConfigChecksOffline(t *testing.T) {
	for _, prefix := range []string{"workstream_defaults", "workstreams"} {
		body := []byte(`{"version":1,"actor":"example","workstream_defaults":{"merge":{"auto_tiers":[-1,4],"approvers":["bad/login"],"auto_merge_delay":"500ms"}}}`)
		want := []string{"workstream_defaults.merge.auto_tiers.0", "workstream_defaults.merge.auto_tiers.1", "workstream_defaults.merge.approvers.0", "workstream_defaults.merge.auto_merge_delay"}
		if prefix == "workstreams" {
			body = []byte(`{"version":1,"actor":"example","workstreams":[{"name":"team","merge":{"auto_tiers":[-1,4],"approvers":["bad/login"],"auto_merge_delay":"500ms"}}]}`)
			want = []string{"workstreams.0.merge.auto_tiers.0", "workstreams.0.merge.auto_tiers.1", "workstreams.0.merge.approvers.0", "workstreams.0.merge.auto_merge_delay"}
		}
		cfg, err := Decode(body)
		if err != nil {
			t.Fatal(err)
		}
		issues := &validation.Issues{All: true}
		cfg.Check(body, issues)
		var paths []string
		for _, issue := range issues.List {
			paths = append(paths, issue.Path)
		}
		if !slices.Equal(paths, want) {
			t.Fatal(paths)
		}
		if _, err := ParseWith(body); err == nil {
			t.Fatal("startup accepted invalid policy")
		}
	}
	body := []byte(`{"version":1,"actor":"example","workstream_defaults":{"merge":{"auto_tiers":[3,1,1],"approvers":[" Team[bot] ","team"],"auto_merge_delay":"600s"},"review":{"trusted_bots":["team"],"required_ai_reviewers":["team"]}},"workstreams":[{"name":"team","merge":{"auto_tiers":[],"approvers":[]}}]}`)
	cfg, err := ParseWith(body)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(*cfg.WorkstreamDefaults.Merge.AutoTiers, []int{1, 3}) || !slices.Equal(*cfg.WorkstreamDefaults.Merge.Approvers, []string{"team"}) || *cfg.WorkstreamDefaults.Merge.AutoMergeDelay != "10m0s" || cfg.Workstreams[0].Merge.AutoTiers == nil || len(*cfg.Workstreams[0].Merge.AutoTiers) != 0 {
		t.Fatal(cfg)
	}
}

func TestMergeApproverTrailingHyphenConfigRefused(t *testing.T) {
	for _, tc := range []struct{ body, path string }{
		{`{"version":1,"actor":"example","workstream_defaults":{"merge":{"approvers":["bad-"]}}}`, "workstream_defaults.merge.approvers.0"},
		{`{"version":1,"actor":"example","workstreams":[{"name":"team","merge":{"approvers":["bad-"]}}]}`, "workstreams.0.merge.approvers.0"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			body := []byte(tc.body)
			cfg, err := Decode(body)
			if err != nil {
				t.Fatal(err)
			}
			issues := &validation.Issues{All: true}
			cfg.Check(body, issues)
			if len(issues.List) != 1 || issues.List[0].Path != tc.path {
				t.Fatalf("config check accepted malformed merge approver: %+v", issues.List)
			}
			if _, err := ParseWith(body); err == nil {
				t.Fatal("startup accepted malformed merge approver")
			}
		})
	}
}
