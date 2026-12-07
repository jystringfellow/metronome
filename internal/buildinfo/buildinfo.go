package buildinfo

import (
	"runtime/debug"
	"sync"
)

var version, commit, modified string

type Info struct {
	Version  string `json:"version"`
	Commit   string `json:"commit"`
	Modified *bool  `json:"modified"`
}

type stamps struct{ version, commit, modified string }

var running = sync.OnceValue(func() Info {
	return resolve(stamps{version, commit, modified}, debug.ReadBuildInfo)
})

func Get() Info {
	info := running()
	if info.Modified != nil {
		info.Modified = new(*info.Modified)
	}
	return info
}

func resolve(stamp stamps, read func() (*debug.BuildInfo, bool)) Info {
	info := Info{Version: stamp.version, Commit: stamp.commit}
	dirty := stamp.modified
	if build, ok := read(); ok {
		if info.Version == "" && build.Main.Version != "(devel)" {
			info.Version = build.Main.Version
		}
		if stamp.commit == "" {
			dirty = ""
			for _, setting := range build.Settings {
				switch setting.Key {
				case "vcs.revision":
					info.Commit = setting.Value
				case "vcs.modified":
					dirty = setting.Value
				}
			}
		}
	}
	if info.Version == "" {
		info.Version = "devel"
	}
	if info.Commit != "" {
		switch dirty {
		case "true":
			info.Modified = new(true)
		case "false":
			info.Modified = new(false)
		}
	}
	return info
}
