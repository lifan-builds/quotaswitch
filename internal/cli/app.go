// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/agy"
	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/desktop"
	"github.com/lifan-builds/quotaswitch/internal/gateway"
	"github.com/lifan-builds/quotaswitch/internal/registry"
	"github.com/lifan-builds/quotaswitch/internal/usage"
	"golang.org/x/term"
)

var Version = "0.5.7"
var Commit = "dev"

const Attribution = "Based on QuotaSwitch by lifan-builds (https://github.com/lifan-builds/quotaswitch)"

type App struct {
	In                    io.Reader
	Out                   io.Writer
	Err                   io.Writer
	Store                 *registry.Store
	Storage               *agy.Storage
	Desktop               *desktop.Manager
	CodexStore            *codex.Store
	CodexUsage            *codex.UsageClient
	ProbeHTTPClient       *http.Client
	CodexOps              *codex.ProcessOps
	CodexAutoRelogin      *codex.AutoReloginer
	CodexIgniteDelay      time.Duration
	Sleep                 func(time.Duration)
	OrcaExec              func(args []string) (stdout, stderr string, exitCode int, err error)
	GHExec                func(args []string) (stdout, stderr string, exitCode int, err error)
	CollectDiagnostics    func() (string, error)
	AntigravityDataDir    string
	GatewaySettingsPath   string
	GatewayListenAddr     string
	AutoContinueTimeout   time.Duration
	Usage                 usage.Provider
	UsageFull             usage.FullProvider
	UsageGroups           usage.GroupsProvider
	UsageIgniter          usage.GroupIgniter
	UpdateURL             string
	UpdateReleaseURL      string
	ExecutablePath        func() (string, error)
	SpawnBackgroundUpdate func(executable string, args []string, env []string) error
	InspectAgyProcesses   func(switchedAt time.Time) agyProcessSummary
	AgyRecoveryOps        *agyRecoveryOps
	Now                   func() time.Time
	TTY                   bool
	OutTTY                bool
	JSON                  bool
	NoColor               bool
	Width                 int
	Height                int
	Command               string
	StdinFile             *os.File
	StdoutFile            *os.File
	StderrFile            *os.File
	reader                *bufio.Reader
	lastNotifiedUpdate    string
	lastQuotaWarning      string
}

func New() (*App, error) {
	store, err := registry.DefaultStore()
	if err != nil {
		return nil, err
	}
	storage := agy.DefaultStorage()
	storage.Backup = store.Backups
	var backupDir string
	if store.Backups != nil {
		backupDir = store.Backups.Dir
	}
	deskMgr := desktop.NewManager("", "", backupDir)
	usageClient := usage.NewClient(Version)
	codexStore, err := codex.DefaultStore()
	if err != nil {
		return nil, err
	}
	return &App{
		In:                  os.Stdin,
		Out:                 os.Stdout,
		Err:                 os.Stderr,
		Store:               store,
		Storage:             storage,
		Desktop:             deskMgr,
		CodexStore:          codexStore,
		CodexUsage:          codex.NewUsageClient(),
		CodexOps:            codex.DefaultProcessOps(),
		AntigravityDataDir:  defaultAntigravityDataDir(),
		GatewaySettingsPath: gateway.DefaultAntigravitySettingsPath(),
		Usage:               usage.NewCache(usageClient),
		UsageFull:           usage.NewFullCache(usageClient),
		UsageGroups:         usageClient,
		UsageIgniter:        usageClient,
		UpdateURL:           defaultUpdateURL,
		UpdateReleaseURL:    defaultUpdateReleaseURL,
		InspectAgyProcesses: inspectHostAgyProcesses,
		Now:                 time.Now,
		TTY:                 term.IsTerminal(int(os.Stdin.Fd())),
		OutTTY:              term.IsTerminal(int(os.Stdout.Fd())),
		StdinFile:           os.Stdin,
		StdoutFile:          os.Stdout,
		StderrFile:          os.Stderr,
	}, nil
}

func (a *App) Run(args []string) int {
	args = a.extractGlobals(args)
	if len(args) == 0 {
		a.Command = "help"
		if a.JSON {
			return a.usageTop("no command specified")
		}
		return a.printHelp()
	}

	command := args[0]
	a.Command = canonicalCommand(command)
	rest := args[1:]
	if shouldCheckForUpdates(command, rest) {
		defer a.maybeNotifyUpdate()
	}
	switch command {
	case "help", "-h", "--help":
		if len(rest) > 1 {
			return a.usageTop("help accepts at most one topic")
		}
		if len(rest) > 0 {
			return a.printCommandHelp(canonicalCommand(rest[0]))
		}
		return a.printHelp()
	case "version", "--version", "-v":
		return a.cmdVersion(rest)
	case "update":
		return a.cmdUpdate(rest)
	case "list", "ls":
		return a.cmdList(rest)
	case "add":
		return a.cmdAdd(rest)
	case "login":
		return a.cmdLogin(rest)
	case "switch", "use":
		return a.cmdSwitch(rest)
	case "prepare-session":
		return a.cmdPrepareSession(rest, runningAgyCount)
	case "rotate":
		return a.cmdRotate(rest)
	case "ignite", "warmup":
		return a.cmdIgnite(rest)
	case "remove", "rm":
		return a.cmdRemove(rest)
	case "alias":
		return a.cmdAlias(rest)
	case "status":
		return a.cmdStatus(rest)
	case "savings":
		return a.cmdSavings(rest)
	case "dash":
		return a.cmdDash(rest)
	case "current":
		return a.cmdCurrent(rest)
	case "import":
		return a.cmdImport(rest)
	case "export":
		return a.cmdExport(rest)
	case "path", "paths":
		return a.cmdPath(rest)
	case "clean":
		return a.cmdClean(rest)
	case "config":
		return a.cmdConfig(rest)
	case "usage":
		return a.cmdUsage(rest)
	case "codex":
		return a.cmdCodex(rest)
	case "health":
		return a.cmdHealth(rest)
	case "probe":
		return a.cmdProbe(rest)
	case "gateway":
		return a.cmdGateway(rest)
	case "service", "daemon":
		return a.cmdService(rest)
	case "report-issue":
		return a.cmdReportIssue(rest)
	default:
		return a.usageTop("unknown command %q", command)
	}
}

func (a *App) extractGlobals(args []string) []string {
	result := make([]string, 0, len(args))
	for i, arg := range args {
		switch arg {
		case "--":
			return append(result, args[i:]...)
		case "--json":
			a.JSON = true
		case "--no-color":
			a.NoColor = true
		default:
			result = append(result, arg)
		}
	}
	return result
}

func (a *App) newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	return fs
}

func (a *App) parseFlags(fs *flag.FlagSet, args []string) (bool, int) {
	err := fs.Parse(reorderArgs(fs, args))
	if err == nil {
		return true, 0
	}
	if errors.Is(err, flag.ErrHelp) {
		return false, a.printCommandHelp(fs.Name())
	}
	return false, a.usage(specForName(fs.Name()), "%v", err)
}

// reorderArgs moves flags before positional arguments. Go's flag package stops
// parsing at the first positional, but users naturally write
// "import file.json --alias work".
func reorderArgs(fs *flag.FlagSet, args []string) []string {
	flags := make([]string, 0, len(args))
	positional := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positional = append(positional, arg)
			positional = append(positional, args[i+1:]...)
			break
		}
		if len(arg) > 1 && arg[0] == '-' && arg != "-" {
			flags = append(flags, arg)
			name := strings.TrimLeft(arg, "-")
			hasValue := false
			if eq := strings.IndexByte(name, '='); eq >= 0 {
				name = name[:eq]
				hasValue = true
			}
			definition := fs.Lookup(name)
			if definition != nil && !hasValue && !isBoolFlag(definition) && i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
			continue
		}
		positional = append(positional, arg)
	}
	return append(flags, positional...)
}

func isBoolFlag(definition *flag.Flag) bool {
	type boolFlag interface{ IsBoolFlag() bool }
	value, ok := definition.Value.(boolFlag)
	return ok && value.IsBoolFlag()
}

func (a *App) failCode(code, hint, format string, args ...any) int {
	return a.errorDoc(1, ErrorDoc{
		Code:    code,
		Message: fmt.Sprintf(format, args...),
		Hint:    hint,
	})
}

func (a *App) registryFailure(err error, action string) int {
	if errors.Is(err, registry.ErrBackup) {
		return a.failCode("backup_error", "Check the backup directory permissions.", "could not back up the account registry")
	}
	return a.failCode("registry_error", "Run `quotaswitch status` to check storage health.", "%s", action)
}

func (a *App) errorDoc(exit int, doc ErrorDoc) int {
	if a.JSON {
		return a.emitJSONError(exit, doc)
	}
	fmt.Fprintf(a.Err, "error: %s\n", doc.Message)
	if doc.Hint != "" {
		fmt.Fprintf(a.Err, "hint: %s\n", doc.Hint)
	}
	return exit
}

func (a *App) warn(format string, args ...any) {
	fmt.Fprintf(a.Err, "warning: "+format+"\n", args...)
}

func (a *App) now() time.Time {
	if a.Now != nil {
		return a.Now().Round(0)
	}
	return time.Now().Round(0)
}

func (a *App) promptWriter() io.Writer {
	if a.JSON {
		return a.Err
	}
	return a.Out
}

func (a *App) cmdVersion(args []string) int {
	check := false
	for _, arg := range args {
		switch arg {
		case "-h", "--help":
			return a.printCommandHelp("version")
		case "--check":
			check = true
		default:
			return a.usageFor("version", "version takes no arguments")
		}
	}
	if check {
		status, err := a.checkForUpdate(true)
		if err != nil {
			return a.failCode("update_check_failed", "Check network access to api.github.com and try again.", "could not check for updates")
		}
		if a.JSON {
			return a.okJSON(status)
		}
		fmt.Fprintf(a.Out, "quotaswitch %s\n", status.Current)
		if status.Latest != "" {
			fmt.Fprintf(a.Out, "latest %s\n", status.Latest)
		}
		if status.Available {
			fmt.Fprintf(a.Out, "update available\n  %s\n", updateInstructions)
		} else {
			fmt.Fprintln(a.Out, "up to date")
		}
		return 0
	}
	if a.JSON {
		return a.okJSON(map[string]string{"version": Version, "commit": Commit, "attribution": Attribution, "license": "AGPL-3.0-only"})
	}
	if Commit != "" && Commit != "dev" {
		fmt.Fprintf(a.Out, "quotaswitch %s (%s)\n%s\nLicense: AGPL-3.0-only with Section 7 attribution terms (ATTRIBUTION.md)\n", Version, Commit, Attribution)
	} else {
		fmt.Fprintf(a.Out, "quotaswitch %s\n%s\nLicense: AGPL-3.0-only with Section 7 attribution terms (ATTRIBUTION.md)\n", Version, Attribution)
	}
	a.maybeNotifyUpdate()
	return 0
}
