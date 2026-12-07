package buildinfo

import (
	"encoding/json"
	"reflect"
	"runtime/debug"
	"testing"
)

func TestResolve(t *testing.T) {
	vcs := func(revision, modified, moduleVersion string) *debug.BuildInfo {
		info := &debug.BuildInfo{Main: debug.Module{Version: moduleVersion}}
		if modified != "" {
			info.Settings = append(info.Settings, debug.BuildSetting{Key: "vcs.modified", Value: modified})
		}
		if revision != "" {
			info.Settings = append(info.Settings, debug.BuildSetting{Key: "vcs.revision", Value: revision})
		}
		return info
	}
	for _, test := range []struct {
		name  string
		stamp stamps
		build *debug.BuildInfo
		want  Info
	}{
		{"clean stamp wins", stamps{"v1", "stamp", "false"}, vcs("vcs", "true", "v2"), Info{"v1", "stamp", new(false)}},
		{"dirty stamp", stamps{"v1", "stamp", "true"}, nil, Info{"v1", "stamp", new(true)}},
		{"empty stamp modified", stamps{"v1", "stamp", ""}, vcs("vcs", "false", "v2"), Info{"v1", "stamp", nil}},
		{"noncanonical stamp modified", stamps{"v1", "stamp", "False"}, nil, Info{"v1", "stamp", nil}},
		{"invalid stamp modified", stamps{"v1", "stamp", "yes"}, nil, Info{"v1", "stamp", nil}},
		{"version only", stamps{version: "v1"}, nil, Info{"v1", "", nil}},
		{"version with VCS", stamps{version: "v1", modified: "false"}, vcs("vcs", "true", "v2"), Info{"v1", "vcs", new(true)}},
		{"clean VCS", stamps{}, vcs("vcs", "false", "(devel)"), Info{"devel", "vcs", new(false)}},
		{"dirty VCS", stamps{}, vcs("vcs", "true", ""), Info{"devel", "vcs", new(true)}},
		{"unknown VCS modified", stamps{modified: "false"}, vcs("vcs", "", ""), Info{"devel", "vcs", nil}},
		{"no VCS revision", stamps{}, vcs("", "false", ""), Info{"devel", "", nil}},
		{"module version", stamps{}, vcs("", "", "v1.2.3"), Info{"v1.2.3", "", nil}},
		{"nothing known", stamps{}, nil, Info{"devel", "", nil}},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := resolve(test.stamp, func() (*debug.BuildInfo, bool) { return test.build, test.build != nil })
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("got %+v, want %+v", got, test.want)
			}
		})
	}
}

func TestUnknownBuildJSON(t *testing.T) {
	info := resolve(stamps{}, func() (*debug.BuildInfo, bool) { return nil, false })
	data, err := json.Marshal(info)
	if err != nil || string(data) != `{"version":"devel","commit":"","modified":null}` {
		t.Fatalf("got %s, %v", data, err)
	}
}
