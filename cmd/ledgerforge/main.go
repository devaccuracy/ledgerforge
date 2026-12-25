// Command ledgerforge runs and administers a LedgerForge deployment.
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
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/httpapi"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
)

// version is set at build time with -ldflags "-X main.version=v2.0.0".
var version = ""

const usage = `LedgerForge: a double-entry ledger for AI agents.

Usage: ledgerforge <command> [flags]

  serve [--no-workers]        migrate, then run the API, the MCP server and the workers
  worker                      run only the background workers
  migrate                     apply database migrations
  workspace create            create a workspace and print its ID
  agent create                create an agent, service or human and print its key
  verify                      check balances and the audit chain
                              (exit 0 clean, 1 findings, 2 could not run, 3 pending only)
  audit export                print checkpoints (to keep as an anchor) or events
  audit resume                accept a changed audit chain, such as after restoring a backup
  receipt verify <file>       check receipts offline
  import-v1                   copy a LedgerForge v1 database into a workspace
  demo                        fill a workspace with a fictional company
  version                     print the version

Run a command with -h for its flags. Configuration comes from LF_* environment variables.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	context.AfterFunc(ctx, stop) // a second signal stops the process at once
	a := &app{getenv: os.Getenv, stdin: os.Stdin, stdout: os.Stdout, stderr: os.Stderr, open: open, environ: os.Environ}
	os.Exit(a.run(ctx, os.Args[1:]))
}

type services struct {
	ledger   domain.LedgerService
	agents   domain.AgentService
	audit    domain.AuditService
	webhooks domain.WebhookService

	ready   func(context.Context) error
	stats   func(context.Context) ([]httpapi.Metric, error)
	migrate func(context.Context) ([]string, error)
	close   func()
}

type app struct {
	getenv         func(string) string
	stdin          io.Reader
	stdout, stderr io.Writer
	open           func(context.Context, config) (services, error) // replaced in tests
	environ        func() []string                                 // NAME=value pairs, only to find unknown names
	requestTimeout time.Duration                                   // shortened in tests
}

func open(ctx context.Context, c config) (services, error) {
	db, err := store.Open(ctx, c.databaseURL, c.maxConns)
	if err != nil {
		return services{}, err
	}
	s, err := wire(db, c)
	if err != nil {
		db.Close()
		return services{}, err
	}
	s.ready, s.migrate, s.close = db.Pool.Ping, db.Migrate, db.Close
	s.stats = func(ctx context.Context) ([]httpapi.Metric, error) { return databaseStats(ctx, db) }
	return s, nil
}

const (
	exitOK      = 0
	exitFailed  = 1
	exitUsage   = 2
	exitPending = 3
)

// exitError carries a specific exit code. A nil err prints nothing.
type exitError struct {
	code int
	err  error
}

func (e exitError) Error() string {
	if e.err == nil {
		return ""
	}
	return e.err.Error()
}

func usageError(format string, args ...any) error {
	return exitError{exitUsage, fmt.Errorf(format, args...)}
}

func (a *app) run(ctx context.Context, args []string) int {
	commands := map[string]func(context.Context, []string) error{
		"serve": a.serve, "worker": a.worker, "migrate": a.migrate, "verify": a.verify, "version": a.version,
		"workspace create": a.workspaceCreate, "agent create": a.agentCreate,
		"audit export": a.auditExport, "audit resume": a.auditResume, "receipt verify": a.receiptVerify,
		"import-v1": a.importV1, "demo": a.demo,
	}
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprint(a.stdout, usage)
		if len(args) == 0 {
			return exitUsage
		}
		return exitOK
	}
	name, rest := args[0], args[1:]
	cmd := commands[name]
	if cmd == nil && len(rest) > 0 {
		name, rest = name+" "+rest[0], rest[1:]
		cmd = commands[name]
	}
	if cmd == nil {
		fmt.Fprintf(a.stderr, "ledgerforge: unknown command %q\n\n%s", strings.Join(args[:min(len(args), 2)], " "), usage)
		return exitUsage
	}
	err := cmd(ctx, rest)
	var exit exitError
	switch {
	case err == nil, errors.Is(err, flag.ErrHelp):
		return exitOK
	case errors.As(err, &exit):
		if exit.err != nil {
			fmt.Fprintf(a.stderr, "ledgerforge %s: %v\n", name, exit.err)
		}
		return exit.code
	}
	fmt.Fprintf(a.stderr, "ledgerforge %s: %v\n", name, err)
	return exitFailed
}

// parse accepts flags before and after positional arguments, and requires exactly want of them.
func (a *app) parse(fs *flag.FlagSet, args []string, want int) ([]string, error) {
	fs.SetOutput(a.stderr)
	var positional []string
	for {
		if err := fs.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil, err
			}
			return nil, exitError{code: exitUsage} // the flag package has printed the problem
		}
		if fs.NArg() == 0 {
			break
		}
		positional, args = append(positional, fs.Arg(0)), fs.Args()[1:]
	}
	if len(positional) != want {
		return nil, usageError("expected %d argument(s), got %d", want, len(positional))
	}
	return positional, nil
}

// connect loads the configuration and opens the services.
func (a *app) connect(ctx context.Context) (services, config, *slog.Logger, error) {
	c, err := loadConfig(a.getenv)
	log := slog.New(slog.NewJSONHandler(a.stderr, &slog.HandlerOptions{Level: c.logLevel}))
	// Before the error, because a misspelt name is often its cause.
	if a.environ != nil {
		for _, name := range unknownVariables(a.environ()) {
			log.Warn("unknown environment variable; it has no effect", "name", name)
		}
	}
	if err != nil {
		return services{}, c, nil, err
	}
	slog.SetDefault(log) // the sealer and the scheduler report background failures here
	s, err := a.open(ctx, c)
	return s, c, log, err
}

func (a *app) version(_ context.Context, args []string) error {
	if _, err := a.parse(flag.NewFlagSet("version", flag.ContinueOnError), args, 0); err != nil {
		return err
	}
	fmt.Fprintln(a.stdout, versionString())
	return nil
}

func versionString() string {
	if version != "" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
		return info.Main.Version
	}
	return "unknown"
}
