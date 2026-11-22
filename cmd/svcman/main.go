// Command svcman keeps podman quadlet files in /etc/containers/systemd in sync
// with a git repository.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/dintel/svcman/internal/config"
	"github.com/dintel/svcman/internal/daemon"
	"github.com/dintel/svcman/internal/gitsync"
	"github.com/dintel/svcman/internal/hostkeys"
	"github.com/dintel/svcman/internal/quadlet"
	"github.com/dintel/svcman/internal/state"
	"github.com/dintel/svcman/internal/systemd"
)

// version is set at build time via -ldflags "-X main.version=...".
var version = "dev"

const defaultConfigPath = "/etc/svcman/config.yaml"

// exit codes
const (
	exitOK    = 0
	exitError = 1
	exitUsage = 2
)

// env carries the process-level dependencies of a subcommand.
type env struct {
	stdin  io.Reader
	stdout io.Writer
	stderr io.Writer
	log    *slog.Logger
}

type command struct {
	name    string
	summary string
	// usesConfig adds the -config flag to the subcommand's flag set
	usesConfig bool
	// args describes positional arguments in usage text
	args string
	run  func(ctx context.Context, e env, configPath string, args []string) error
}

var commands = []command{
	{name: "run", summary: "run the sync daemon", usesConfig: true, run: cmdRun},
	{name: "trust-host", summary: "scan and confirm the repo's SSH host keys", usesConfig: true, run: cmdTrustHost},
	{name: "validate", summary: "validate a quadlet directory (for CI)", args: "<dir>", run: cmdValidate},
	{name: "status", summary: "print the last reconcile state", usesConfig: true, run: cmdStatus},
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// run dispatches to a subcommand and returns the process exit code.
func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stderr)
		return exitUsage
	}
	name := args[0]
	if name == "-h" || name == "-help" || name == "--help" || name == "help" {
		usage(stdout)
		return exitOK
	}
	if name == "-version" || name == "--version" || name == "version" {
		_, _ = fmt.Fprintln(stdout, "svcman", version)
		return exitOK
	}

	var cmd *command
	for i := range commands {
		if commands[i].name == name {
			cmd = &commands[i]
			break
		}
	}
	if cmd == nil {
		_, _ = fmt.Fprintf(stderr, "svcman: unknown subcommand %q\n\n", name)
		usage(stderr)
		return exitUsage
	}

	fs := flag.NewFlagSet("svcman "+cmd.name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	var configPath string
	if cmd.usesConfig {
		fs.StringVar(&configPath, "config", defaultConfigPath, "path to the config file")
	}
	fs.Usage = func() {
		_, _ = fmt.Fprintf(fs.Output(), "usage: svcman %s [flags] %s\n\n%s\n", cmd.name, cmd.args, cmd.summary)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsage
	}

	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	e := env{stdin: stdin, stdout: stdout, stderr: stderr, log: logger}
	if err := cmd.run(ctx, e, configPath, fs.Args()); err != nil {
		_, _ = fmt.Fprintf(stderr, "svcman %s: %v\n", cmd.name, err)
		if _, ok := errors.AsType[usageError](err); ok {
			fs.Usage()
			return exitUsage
		}
		return exitError
	}
	return exitOK
}

// usageError marks errors caused by wrong command-line arguments.
type usageError struct{ msg string }

func (u usageError) Error() string { return u.msg }

func usage(w io.Writer) {
	_, _ = fmt.Fprintf(w, "svcman %s - GitOps sync of podman quadlets\n\nusage: svcman <subcommand> [flags]\n\nsubcommands:\n", version)
	for _, c := range commands {
		_, _ = fmt.Fprintf(w, "  %-11s %s\n", c.name, c.summary)
	}
	_, _ = fmt.Fprintln(w, "\nrun 'svcman <subcommand> -h' for subcommand flags")
}

func noArgs(args []string) error {
	if len(args) > 0 {
		return usageError{msg: fmt.Sprintf("unexpected arguments: %v", args)}
	}
	return nil
}

func cmdRun(ctx context.Context, e env, configPath string, args []string) error {
	if err := noArgs(args); err != nil {
		return err
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("invalid config %s:\n%w", configPath, err)
	}
	for _, w := range cfg.Warnings() {
		e.log.Warn("config", "warning", w)
	}
	mgr, err := systemd.NewDBus()
	if err != nil {
		return err
	}
	e.log.Info("starting", "version", version, "repo", cfg.Repo.URL, "branch", cfg.Repo.Branch,
		"target_dir", cfg.TargetDir, "poll_interval", cfg.PollInterval, "webhook", cfg.Webhook.Listen)
	return daemon.Run(ctx, cfg, daemon.Deps{
		NewSyncer: func(cfg *config.Config) (daemon.Syncer, error) {
			return gitsync.New(gitsync.Options{Repo: cfg.Repo, StateDir: cfg.StateDir, Logger: e.log})
		},
		Systemd: mgr,
		Version: version,
		Logger:  e.log,
	})
}

func cmdTrustHost(ctx context.Context, e env, configPath string, args []string) error {
	if err := noArgs(args); err != nil {
		return err
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	return hostkeys.Trust(ctx, hostkeys.Options{URL: cfg.Repo.URL, StateDir: cfg.StateDir, In: e.stdin, Out: e.stdout})
}

func cmdValidate(_ context.Context, e env, _ string, args []string) error {
	if len(args) != 1 {
		return usageError{msg: "expected exactly one directory argument"}
	}
	tree, readIssues, err := quadlet.ReadDir(args[0])
	if err != nil {
		return err
	}
	rep := quadlet.Validate(tree)
	errs := append(readIssues, rep.Errors...)
	quadlet.SortIssues(errs)

	for _, i := range errs {
		_, _ = fmt.Fprintln(e.stdout, i.String())
	}
	for _, w := range rep.Warnings {
		_, _ = fmt.Fprintln(e.stdout, "warning: "+w.String())
	}

	counts := map[quadlet.Kind]int{}
	for _, f := range rep.Files {
		counts[f.Kind]++
	}
	dropIns := counts[quadlet.KindUnitDropIn] + counts[quadlet.KindPrefixDropIn] + counts[quadlet.KindTypeDropIn]
	units := rep.UnitList()
	_, _ = fmt.Fprintf(e.stdout, "%d files (%d quadlet, %d drop-in, %d support), %d units",
		len(tree), counts[quadlet.KindQuadlet], dropIns, counts[quadlet.KindSupport]+counts[quadlet.KindMarker], len(units))
	if len(units) > 0 {
		// units svcman doesn't start are marked with their policy
		shown := make([]string, len(units))
		for i, u := range units {
			shown[i] = u
			if pol := rep.Policies[u]; pol != quadlet.PolicyAuto {
				shown[i] += " (" + pol.String() + ")"
			}
		}
		_, _ = fmt.Fprintf(e.stdout, ": %s", strings.Join(shown, ", "))
	}
	_, _ = fmt.Fprintf(e.stdout, "\n%d errors, %d warnings\n", len(errs), len(rep.Warnings))

	if len(errs) > 0 {
		return fmt.Errorf("validation failed with %d errors", len(errs))
	}
	return nil
}

func cmdStatus(_ context.Context, e env, configPath string, args []string) error {
	if err := noArgs(args); err != nil {
		return err
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	st, err := state.Load(state.Path(cfg.StateDir))
	if err != nil {
		return err
	}
	return state.Format(e.stdout, st, time.Now())
}
