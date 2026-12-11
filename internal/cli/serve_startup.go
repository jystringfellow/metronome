package cli

import (
	"context"
	"encoding/json"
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
	"github.com/jystringfellow/metronome/internal/validation"
)

func globalFlags(errOut io.Writer, fallbackServer string) (fs *flag.FlagSet, server, actor, requestID *string) {
	fs = flag.NewFlagSet("metronome", flag.ContinueOnError)
	fs.SetOutput(errOut)
	fs.Usage = func() { fmt.Fprint(errOut, usage) }
	server = fs.String("server", envOr("METRONOME_URL", fallbackServer), "")
	actor = fs.String("as", envOr("METRONOME_ACTOR", os.Getenv("USER")), "")
	requestID = fs.String("request-id", "", "")
	return
}

func Main(ctx context.Context, argv []string, out, errOut io.Writer) int {
	executable := secretenv.ExecutableAtStartup()
	if marker, present := os.LookupEnv(secretenv.Marker); present {
		snapshot, err := secretenv.Receive(marker, argv, func(snapshot secretenv.Snapshot) ([]string, bool) {
			global, _, _, _ := globalFlags(io.Discard, defaultServer)
			if err := global.Parse(argv[1:]); err != nil || global.NArg() == 0 || global.Arg(0) != "serve" {
				return nil, false
			}
			startup := parseServeFlags(global.Args()[1:])
			if startup.flagErr != nil || snapshot.ConfigPresent != (*startup.configPath != "") || startup.validateDB(snapshot.Config) != nil {
				return nil, false
			}
			if !validReceivedFiles(startup.secretNames, snapshot) {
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
	standby                            *bool
	standbyHold, drainDelay            *time.Duration
	advertiseURL                       *string
	advertiseGlobal                    *bool
	advertiseGlobalCIDRs               []string
	fs                                 *flag.FlagSet
	addr, dbPath, dbEnv, configPath    *string
	tick                               *time.Duration
	filesOnly                          *bool
	secretNames                        []string
	mergeAuth                          func(*instance.Config)
	flagErr, readErr, dbErr, screenErr error
	snapshot                           secretenv.Snapshot
	original                           []string
	diagnosticSecrets                  []string
	checking                           bool
}

func parseServeFlags(args []string) *serveStartup {
	fs := newFlags("serve")
	startup := instanceStartupFlags(fs)
	startup.addr = fs.String("addr", "127.0.0.1:7340", "")
	startup.tick = fs.Duration("tick", 30*time.Second, "")
	startup.configPath = fs.String("config", "", "")
	startup.standby = fs.Bool("standby", false, "wait for the PostgreSQL writer lock")
	startup.standbyHold = fs.Duration("standby-hold", 25*time.Second, "maximum standby request hold")
	startup.advertiseGlobal = fs.Bool("advertise-allow-global", false, "accept a global-unicast IP in --advertise-url and in the writer address a standby reads, for clusters whose pod IPs are not private")
	fs.Func("advertise-allow-global-cidr", "with --advertise-allow-global, accept only global-unicast IPs inside this CIDR (repeatable or comma-separated)", func(value string) error {
		startup.advertiseGlobalCIDRs = append(startup.advertiseGlobalCIDRs, strings.Split(value, ",")...)
		return nil
	})
	startup.advertiseURL = fs.String("advertise-url", "", "address where this process serves HTTP, published for standbys to forward to")
	startup.drainDelay = fs.Duration("drain-delay", 3*time.Second, "PostgreSQL signal drain delay")
	startup.flagErr = parse(fs, args, 0)
	return startup
}

func instanceStartupFlags(fs *flag.FlagSet) *serveStartup {
	startup := &serveStartup{
		fs:     fs,
		dbPath: fs.String("db", "metronome.db", ""), dbEnv: fs.String("db-env", "", ""),
		filesOnly: fs.Bool("secret-files-only", false, ""), mergeAuth: authFlags(fs),
	}
	fs.Func("secret-file", "", func(name string) error {
		startup.secretNames = append(startup.secretNames, name)
		return nil
	})
	return startup
}

func (startup *serveStartup) validateDB(config []byte) error {
	issues := &validation.Issues{}
	startup.checkDBConfig(config, issues)
	return issues.First()
}

func (startup *serveStartup) checkDBConfig(config []byte, issues *validation.Issues) {
	directSet, envSet := dbFlagSelection(startup.fs, "db", "db-env")
	if !envSet {
		return
	}
	if slices.Contains(instance.TokenEnvNames(config), *startup.dbEnv) {
		if issues.Add("--db-env", usagef("connector token environment variable cannot also be used by --db-env")) {
			return
		}
	}
	if directSet {
		if issues.Add("--db-env", usagef("--db and --db-env are mutually exclusive")) {
			return
		}
	}
	if !instance.ValidDBEnv(*startup.dbEnv) {
		issues.Add("--db-env", usagef("invalid or reserved --db-env name"))
	}
}

func validReceivedFiles(names []string, snapshot secretenv.Snapshot) bool {
	files, err := resolveSecretFilesWith(names, func(name string) (string, bool) {
		if entry, ok := snapshot.Entries[name]; ok && entry.Set {
			return entry.Value, true
		}
		return syscall.Getenv(name)
	}, func(name string) (string, error) {
		value, ok := snapshot.Files[name]
		if !ok || value == "" || len(value) > maxSecretFile || strings.ContainsRune(value, 0) {
			return "", secretenv.ErrReceive
		}
		return value, nil
	})
	return err == nil && len(files) == len(snapshot.Files)
}

func (a *app) prepareServe(args []string) error {
	startup := parseServeFlags(args)
	a.startup = startup
	if startup.flagErr != nil {
		return startup.flagErr
	}
	startup.original = os.Environ()
	if a.received != nil {
		startup.snapshot = *a.received
		for name, entry := range startup.snapshot.Entries {
			if entry.Set {
				startup.original = append(startup.original, name+"="+entry.Value)
			}
		}
	} else {
		original := make(map[string]secretenv.Entry, len(startup.original))
		for _, item := range startup.original {
			name, value, _ := strings.Cut(item, "=")
			original[name] = secretenv.Entry{Value: value, Set: true}
		}
		var err error
		startup.snapshot.Files, err = resolveSecretFilesFromEnv(startup.secretNames, func(name string) (string, bool) {
			entry := original[name]
			return entry.Value, entry.Set
		})
		if err != nil {
			return err
		}
		startup.snapshot.ConfigPresent = *startup.configPath != ""
		if startup.snapshot.ConfigPresent {
			startup.snapshot.Config, startup.readErr = instance.ReadConfig(*startup.configPath)
		}
		startup.snapshot.Entries = map[string]secretenv.Entry{}
		for _, name := range secretenv.Names(*startup.dbEnv, startup.snapshot.Config) {
			startup.snapshot.Entries[name] = original[name]
		}
	}
	a.fileSecrets = startup.snapshot.Files
	redactionEnv := slices.Clone(startup.original)
	for name, value := range a.fileSecrets {
		redactionEnv = append(redactionEnv, name+"="+value)
	}
	a.envSecrets = environmentSecrets(redactionEnv)
	add := func(value string) {
		for _, form := range diagnosticSecretForms(value) {
			if !slices.Contains(a.envSecrets, form) {
				a.envSecrets = append(a.envSecrets, form)
			}
		}
	}
	var refs struct {
		SkillSources []struct {
			TokenEnv string `json:"token_env"`
		} `json:"skill_sources"`
	}
	_ = json.Unmarshal(startup.snapshot.Config, &refs)
	for _, source := range refs.SkillSources {
		if source.TokenEnv != "" {
			add(a.serveGetenv(source.TokenEnv))
		}
	}
	sortSecrets(a.envSecrets)
	a.useCapturedAppEnv()
	startup.dbErr = startup.validateDB(startup.snapshot.Config)
	if startup.readErr != nil || startup.dbErr != nil || a.received != nil || a.secretHandoff == nil {
		return nil
	}
	connectorNames := map[string]bool{}
	for _, name := range instance.TokenEnvNames(startup.snapshot.Config) {
		connectorNames[name] = true
	}
	startup.screenErr = a.checkSecretFilePolicy(*startup.dbEnv, connectorNames, *startup.filesOnly)
	if startup.screenErr != nil {
		return nil
	}
	for _, entry := range startup.snapshot.Entries {
		if entry.Value != "" {
			if size, ok := a.secretHandoff(startup.snapshot).(secretenv.SizeError); ok {
				return size
			}
			return secretenv.ErrHandoff
		}
	}
	return nil
}

func (a *app) useCapturedAppEnv() {
	if a.auth == nil {
		return
	}
	ambient := a.auth.getenv
	a.auth.getenv = func(name string) string {
		if name == appKeyEnv+"_FILE" && a.fileSecrets[appKeyEnv] != "" {
			return ""
		}
		if value, ok := a.fileSecrets[name]; ok {
			return value
		}
		if a.received != nil || !a.auth.customGetenv {
			if entry, ok := a.startup.snapshot.Entries[name]; ok || a.startup.checking {
				return entry.Value
			}
		}
		return ambient(name)
	}
}

func (a *app) serveGetenv(name string) string {
	if value, ok := a.fileSecrets[name]; ok {
		return value
	}
	if a.startup != nil {
		if entry, ok := a.startup.snapshot.Entries[name]; ok || a.startup.checking {
			return entry.Value
		}
	}
	return os.Getenv(name)
}

func (a *app) originalEnviron() []string {
	if a.startup != nil {
		return a.startup.original
	}
	return os.Environ()
}

func (a *app) inheritedEnviron() []string {
	return a.withoutCaptured(os.Environ())
}

func (a *app) withoutCaptured(base []string) []string {
	if a.startup == nil {
		return base
	}
	return slices.DeleteFunc(base, func(item string) bool {
		name, _, _ := strings.Cut(item, "=")
		_, captured := a.startup.snapshot.Entries[name]
		return captured
	})
}
