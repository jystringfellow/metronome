package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/jystringfellow/metronome/internal/instance"
	"github.com/jystringfellow/metronome/internal/secretenv"
)

func globalFlags(errOut io.Writer) (fs *flag.FlagSet, server, actor, requestID *string) {
	fs = flag.NewFlagSet("metronome", flag.ContinueOnError)
	fs.SetOutput(errOut)
	fs.Usage = func() { fmt.Fprint(errOut, usage) }
	server = fs.String("server", envOr("METRONOME_URL", defaultServer), "")
	actor = fs.String("as", envOr("METRONOME_ACTOR", os.Getenv("USER")), "")
	requestID = fs.String("request-id", "", "")
	return
}

func Main(ctx context.Context, argv []string, out, errOut io.Writer) int {
	executable := secretenv.ExecutableAtStartup()
	if marker, present := os.LookupEnv(secretenv.Marker); present {
		snapshot, err := secretenv.Receive(marker, argv, func(snapshot secretenv.Snapshot) ([]string, bool) {
			global, _, _, _ := globalFlags(io.Discard)
			if err := global.Parse(argv[1:]); err != nil || global.NArg() == 0 || global.Arg(0) != "serve" {
				return nil, false
			}
			startup := parseServeFlags(global.Args()[1:])
			if startup.flagErr != nil || snapshot.ConfigPresent != (*startup.configPath != "") || startup.validateDB(snapshot.Config) != nil {
				return nil, false
			}
			return secretenv.Names(*startup.dbEnv, snapshot.Config), true
		})
		if err != nil {
			fmt.Fprintf(errOut, "metronome: %s\n", err)
			return 1
		}
		return RunWithDeps(ctx, argv[1:], out, errOut, Deps{Received: &snapshot})
	}
	return RunWithDeps(ctx, argv[1:], out, errOut, Deps{Handoff: func(snapshot secretenv.Snapshot) error {
		return secretenv.Handoff(snapshot, argv, executable, syscall.Exec)
	}})
}

type serveStartup struct {
	fs                              *flag.FlagSet
	addr, dbPath, dbEnv, configPath *string
	tick                            *time.Duration
	mergeAuth                       func(*instance.Config)
	flagErr, readErr, dbErr         error
	snapshot                        secretenv.Snapshot
}

func parseServeFlags(args []string) *serveStartup {
	fs := newFlags("serve")
	startup := &serveStartup{
		fs: fs, addr: fs.String("addr", "127.0.0.1:7340", ""),
		dbPath: fs.String("db", "metronome.db", ""), dbEnv: fs.String("db-env", "", ""),
		tick: fs.Duration("tick", 30*time.Second, ""), configPath: fs.String("config", "", ""),
		mergeAuth: authFlags(fs),
	}
	startup.flagErr = parse(fs, args, 0)
	return startup
}

func (startup *serveStartup) validateDB(config []byte) error {
	directSet, envSet := dbFlagSelection(startup.fs, "db", "db-env")
	if !envSet {
		return nil
	}
	if slices.Contains(instance.TokenEnvNames(config), *startup.dbEnv) {
		return usagef("connector token environment variable cannot also be used by --db-env")
	}
	if directSet {
		return usagef("--db and --db-env are mutually exclusive")
	}
	if !instance.ValidDBEnv(*startup.dbEnv) {
		return usagef("invalid or reserved --db-env name")
	}
	return nil
}

func (a *app) prepareServe(args []string) (func(), error) {
	startup := parseServeFlags(args)
	a.startup = startup
	noop := func() {}
	if startup.flagErr != nil {
		return noop, nil
	}
	if a.received != nil {
		startup.snapshot = *a.received
	} else {
		startup.snapshot.ConfigPresent = *startup.configPath != ""
		if startup.snapshot.ConfigPresent {
			startup.snapshot.Config, startup.readErr = instance.ReadConfig(*startup.configPath)
		}
	}
	startup.dbErr = startup.validateDB(startup.snapshot.Config)
	if startup.readErr != nil || startup.dbErr != nil {
		return noop, nil
	}
	if a.received != nil {
		environ := os.Environ()
		for name, entry := range startup.snapshot.Entries {
			if entry.Set {
				environ = append(environ, name+"="+entry.Value)
			}
		}
		a.envSecrets = environmentSecrets(environ)
		a.useCapturedAppEnv()
		return noop, nil
	}
	original := map[string]secretenv.Entry{}
	startup.snapshot.Entries = map[string]secretenv.Entry{}
	nonempty := false
	for _, name := range secretenv.Names(*startup.dbEnv, startup.snapshot.Config) {
		value, set := os.LookupEnv(name)
		original[name] = secretenv.Entry{Value: value, Set: set}
		if strings.HasPrefix(name, "METRONOME_GITHUB_APP_") {
			value = a.auth.getenv(name)
			set = set || value != ""
		}
		startup.snapshot.Entries[name] = secretenv.Entry{Value: value, Set: set}
		nonempty = nonempty || value != ""
	}
	if a.secretHandoff != nil && nonempty {
		if size, ok := a.secretHandoff(startup.snapshot).(secretenv.SizeError); ok {
			return nil, size
		}
		return nil, secretenv.ErrHandoff
	}
	restore := func() {
		for name, entry := range original {
			if entry.Set {
				_ = os.Setenv(name, entry.Value)
			} else {
				_ = os.Unsetenv(name)
			}
		}
	}
	for name := range original {
		if os.Unsetenv(name) != nil {
			restore()
			return nil, secretenv.ErrHandoff
		}
	}
	a.useCapturedAppEnv()
	return restore, nil
}

func (a *app) useCapturedAppEnv() {
	ambient := a.auth.getenv
	a.auth.getenv = func(name string) string {
		if entry, ok := a.startup.snapshot.Entries[name]; ok {
			return entry.Value
		}
		return ambient(name)
	}
}

func (a *app) serveGetenv(name string) string {
	if a.startup != nil {
		if entry, ok := a.startup.snapshot.Entries[name]; ok {
			return entry.Value
		}
	}
	return os.Getenv(name)
}
