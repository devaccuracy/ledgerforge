package main

import (
	"context"
	"errors"
	"flag"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/importv1"
)

// importV1 reads the v1 database URL from the environment, because arguments are visible to
// every user of the machine.
func (a *app) importV1(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("import-v1", flag.ContinueOnError)
	workspace := fs.String("workspace", "", "ID of an empty v2 workspace (required)")
	if _, err := a.parse(fs, args, 0); err != nil {
		return err
	}
	from := a.getenv("LF_V1_DATABASE_URL")
	if *workspace == "" || from == "" {
		return usageError("--workspace and the LF_V1_DATABASE_URL environment variable are required")
	}
	src, err := pgx.Connect(ctx, from)
	if err != nil {
		return errors.New("cannot connect to the v1 database at LF_V1_DATABASE_URL")
	}
	defer src.Close(context.WithoutCancel(ctx)) //nolint:errcheck // read-only
	s, _, _, err := a.connect(ctx)
	if err != nil {
		return err
	}
	defer s.close()
	who, err := s.agents.ActAsHuman(ctx, operator(*workspace), "import-v1", "Import from v1", []string{
		domain.ScopeLedgerRead, domain.ScopeLedgerWrite, domain.ScopeTransfersRead, domain.ScopeTransfersWrite,
	})
	if err != nil {
		return err
	}
	report, err := importv1.Run(ctx, src, s.ledger, who, func(format string, args ...any) {
		fmt.Fprintf(a.stderr, format+"\n", args...)
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(a.stderr, "Done. All %d accounts match v1.\n", report.Verified)
	if n := len(report.Unbounded); n > 0 {
		fmt.Fprintf(a.stderr, "%d accounts went below zero in v1 or stand for the outside world, so they have no floor. Review them.\n", n)
	}
	if report.KeysNotImported > 0 {
		fmt.Fprintf(a.stderr, "%d v1 API keys cannot be imported. Create agents, policies and new keys in v2.\n", report.KeysNotImported)
	}
	return printJSON(a, report)
}
