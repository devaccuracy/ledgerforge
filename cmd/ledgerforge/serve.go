package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/devaccuracy/ledgerforge/v2/internal/httpapi"
	"github.com/devaccuracy/ledgerforge/v2/internal/mcp"
)

const shutdownGrace = 30 * time.Second

func (a *app) serve(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	noWorkers := fs.Bool("no-workers", false, "serve HTTP only; run `ledgerforge worker` separately")
	if _, err := a.parse(fs, args, 0); err != nil {
		return err
	}
	s, c, log, err := a.connect(ctx)
	if err != nil {
		return err
	}
	defer s.close()
	applied, err := s.migrate(ctx)
	if err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	log.Info("database ready", "migrations_applied", len(applied))

	o := httpapi.Options{Ledger: s.ledger, Agents: s.agents, Audit: s.audit, Webhooks: s.webhooks,
		Ready: s.ready, Stats: s.stats, Timeout: a.requestTimeout, OperatorToken: c.operatorToken, RateLimit: c.rateLimit,
		ClientIPHeader: c.clientIPHeader, Logger: log}
	if c.mcpEnabled {
		o.MCP = mcp.New(mcp.Options{Ledger: s.ledger, Agents: s.agents, Audit: s.audit, Actor: httpapi.ActorFrom, Logger: log, Version: versionString()})
	}
	ln, err := net.Listen("tcp", c.listen)
	if err != nil {
		return err
	}
	servers := []server{{ln, httpapi.New(o)}}
	if c.operatorListen != "" {
		private, err := net.Listen("tcp", c.operatorListen)
		if err != nil {
			_ = ln.Close()
			return err
		}
		public, full := httpapi.NewSplit(o)
		servers = []server{{ln, public}, {private, full}}
		log.Info("listening for the operator", "address", private.Addr().String())
	}
	log.Info("listening", "address", ln.Addr().String(), "version", versionString(), "mcp", c.mcpEnabled, "workers", !*noWorkers)

	workersCtx, stopWorkers := context.WithCancel(ctx)
	defer stopWorkers()
	workers := make(chan struct{})
	go func() {
		defer close(workers)
		if !*noWorkers {
			runWorkers(workersCtx, log, s.jobs())
		}
	}()
	err = serveAll(ctx, servers, log, shutdownGrace)
	stopWorkers()
	<-workers
	log.Info("stopped")
	return err
}

type server struct {
	ln net.Listener
	h  http.Handler
}

// serveAll serves until ctx ends or one server fails, and then stops all of them.
func serveAll(ctx context.Context, servers []server, log *slog.Logger, grace time.Duration) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	errs := make(chan error, len(servers))
	for _, s := range servers {
		go func() {
			defer cancel()
			errs <- serveHTTP(ctx, s.ln, s.h, log, grace)
		}()
	}
	var all []error
	for range servers {
		all = append(all, <-errs)
	}
	return errors.Join(all...)
}

// serveHTTP serves until ctx ends, then stops accepting and waits for requests in progress.
func serveHTTP(ctx context.Context, ln net.Listener, h http.Handler, log *slog.Logger, grace time.Duration) error {
	srv := &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      5 * time.Minute, // audit verification of a large workspace is slow
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    32 << 10,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
	failed := make(chan error, 1)
	go func() { failed <- srv.Serve(ln) }()
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down; finishing requests in progress")
	graceCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), grace)
	defer cancel()
	if err := srv.Shutdown(graceCtx); err != nil {
		_ = srv.Close()
		return fmt.Errorf("some requests did not finish within %s: %w", grace, err)
	}
	if err := <-failed; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func (a *app) worker(ctx context.Context, args []string) error {
	if _, err := a.parse(flag.NewFlagSet("worker", flag.ContinueOnError), args, 0); err != nil {
		return err
	}
	s, _, log, err := a.connect(ctx)
	if err != nil {
		return err
	}
	defer s.close()
	log.Info("workers running", "version", versionString())
	runWorkers(ctx, log, s.jobs())
	log.Info("stopped")
	return nil
}

func (a *app) migrate(ctx context.Context, args []string) error {
	if _, err := a.parse(flag.NewFlagSet("migrate", flag.ContinueOnError), args, 0); err != nil {
		return err
	}
	s, _, _, err := a.connect(ctx)
	if err != nil {
		return err
	}
	defer s.close()
	applied, err := s.migrate(ctx)
	for _, name := range applied {
		fmt.Fprintln(a.stdout, "applied", name)
	}
	if err == nil && len(applied) == 0 {
		fmt.Fprintln(a.stdout, "the database is up to date")
	}
	return err
}
