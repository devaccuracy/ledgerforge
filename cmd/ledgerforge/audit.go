package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
)

// workspaces returns one named workspace, or all of them.
func (s services) workspaces(ctx context.Context, only string) ([]string, error) {
	if only != "" {
		w, err := s.agents.GetWorkspace(ctx, operator(only))
		if err != nil {
			return nil, err
		}
		return []string{w.ID}, nil
	}
	var ids []string
	err := eachPage(func(o domain.ListOptions) (domain.Page[domain.Workspace], error) {
		return s.agents.ListWorkspaces(ctx, operator(""), o)
	}, func(w domain.Workspace) error { ids = append(ids, w.ID); return nil })
	return ids, err
}

func eachPage[T any](list func(domain.ListOptions) (domain.Page[T], error), visit func(T) error) error {
	o := domain.ListOptions{Limit: 200}
	for {
		p, err := list(o)
		if err != nil {
			return err
		}
		for _, v := range p.Data {
			if err := visit(v); err != nil {
				return err
			}
		}
		if p.NextCursor == "" {
			return nil
		}
		o.Cursor = p.NextCursor
	}
}

type workspaceReport struct {
	WorkspaceID string `json:"workspace_id"`
	domain.AuditReport
}

// verify exits 0 when clean, 1 on findings, 2 when it could not run, 3 when the only thing
// wrong is events that are not sealed yet.
func (a *app) verify(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	workspace := fs.String("workspace", "", "workspace ID; default all")
	anchorFile := fs.String("anchor", "", "file with checkpoints exported earlier by `ledgerforge audit export`")
	asJSON := fs.Bool("json", false, "print the full reports as JSON")
	if _, err := a.parse(fs, args, 0); err != nil {
		return err
	}
	reports, err := a.verifyAll(ctx, *workspace, *anchorFile)
	if err != nil {
		return exitError{exitUsage, err}
	}
	if *asJSON {
		if err := printJSON(a, reports); err != nil {
			return exitError{exitUsage, err}
		}
	}
	var findings int
	var pending int64
	for _, r := range reports {
		findings += len(r.Findings)
		if !r.OK && len(r.Findings) == 0 && r.Pending == 0 {
			findings++ // never report a failed check as clean
		}
		pending += r.Pending
		if *asJSON {
			continue
		}
		fmt.Fprintf(a.stdout, "%s: %d accounts, %d entries, %d transfers, %d events, %d checkpoints (%d signed, %d unsigned; signed from event %d) checked; anchored up to event: %d; pending: %d; findings: %d\n",
			r.WorkspaceID, r.Accounts, r.Entries, r.Transfers, r.Events, r.Checkpoints, r.Signed, r.Unsigned, r.SignedFromSeq, r.AnchoredSeq, r.Pending, len(r.Findings))
		for _, f := range r.Findings {
			fmt.Fprintf(a.stdout, "  FINDING %s %s: %s", f.Kind, f.Subject, f.Message)
			if f.Expected != "" || f.Actual != "" {
				fmt.Fprintf(a.stdout, " (expected %s, found %s)", f.Expected, f.Actual)
			}
			fmt.Fprintln(a.stdout)
		}
	}
	switch {
	case findings > 0:
		return exitError{exitFailed, fmt.Errorf("%d finding(s)", findings)}
	case pending > 0:
		return exitError{exitPending, fmt.Errorf("no findings, but %d event(s) are not sealed yet", pending)}
	}
	return nil
}

func (a *app) verifyAll(ctx context.Context, workspace, anchorFile string) ([]workspaceReport, error) {
	anchors := map[string][]domain.Checkpoint{}
	if anchorFile != "" {
		data, err := os.ReadFile(anchorFile)
		if err != nil {
			return nil, err
		}
		var list []domain.Checkpoint
		if err := json.Unmarshal(data, &list); err != nil {
			return nil, fmt.Errorf("%s is not a list of checkpoints: %w", anchorFile, err)
		}
		if len(list) == 0 {
			return nil, fmt.Errorf("%s has no checkpoints", anchorFile)
		}
		for _, c := range list {
			anchors[c.WorkspaceID] = append(anchors[c.WorkspaceID], c)
		}
		if workspace != "" && anchors[workspace] == nil {
			return nil, fmt.Errorf("%s has no checkpoints of %s", anchorFile, workspace)
		}
	}
	s, _, _, err := a.connect(ctx)
	if err != nil {
		return nil, err
	}
	defer s.close()
	ids, err := s.workspaces(ctx, workspace)
	if err != nil {
		return nil, err
	}
	reports := []workspaceReport{}
	for _, id := range ids {
		r, err := s.audit.Verify(ctx, operator(id), anchors[id])
		if err != nil {
			return nil, fmt.Errorf("%s: %w", id, err)
		}
		reports = append(reports, workspaceReport{id, r})
	}
	if workspace == "" {
		// An anchored workspace that is gone is the largest change of all.
		for id, list := range anchors {
			if !slices.Contains(ids, id) {
				reports = append(reports, workspaceReport{id, domain.AuditReport{Anchored: true, Findings: []domain.Finding{{
					Kind: "workspace_missing", Subject: id, Message: fmt.Sprintf("the anchor has %d checkpoint(s) of a workspace that no longer exists", len(list))}}}})
			}
		}
	}
	if len(reports) == 0 {
		return nil, errors.New("there are no workspaces to check; is this the right database?")
	}
	return reports, nil
}

func (a *app) auditExport(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("audit export", flag.ContinueOnError)
	workspace := fs.String("workspace", "", "workspace ID; default all for checkpoints, required for events")
	what := fs.String("what", "checkpoints", "checkpoints: a JSON list for `verify --anchor`; events: one JSON object per line, newest first")
	if _, err := a.parse(fs, args, 0); err != nil {
		return err
	}
	if *what != "checkpoints" && *what != "events" {
		return usageError("--what must be checkpoints or events")
	}
	if *what == "events" && *workspace == "" {
		return usageError("--workspace is required to export events")
	}
	s, _, _, err := a.connect(ctx)
	if err != nil {
		return err
	}
	defer s.close()
	ids, err := s.workspaces(ctx, *workspace)
	if err != nil {
		return err
	}
	if *what == "events" {
		enc := json.NewEncoder(a.stdout)
		enc.SetEscapeHTML(false)
		return eachPage(func(o domain.ListOptions) (domain.Page[domain.Event], error) {
			return s.audit.ListEvents(ctx, operator(ids[0]), domain.EventFilter{ListOptions: o})
		}, func(e domain.Event) error { return enc.Encode(e) })
	}
	all := []domain.Checkpoint{}
	for _, id := range ids {
		start := len(all)
		err := eachPage(func(o domain.ListOptions) (domain.Page[domain.Checkpoint], error) {
			return s.audit.ListCheckpoints(ctx, operator(id), o)
		}, func(c domain.Checkpoint) error { all = append(all, c); return nil })
		if err != nil {
			return fmt.Errorf("%s: %w", id, err)
		}
		slices.Reverse(all[start:])
	}
	fmt.Fprintf(a.stderr, "Exported %d checkpoint(s). Keep the file where this database's administrators cannot change it.\n", len(all))
	return printJSON(a, all)
}

// auditResume accepts the present chain. It is the only way to end a sealing stop.
func (a *app) auditResume(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("audit resume", flag.ContinueOnError)
	workspace := fs.String("workspace", "", "workspace ID (required)")
	if _, err := a.parse(fs, args, 0); err != nil {
		return err
	}
	if *workspace == "" {
		return usageError("--workspace is required")
	}
	s, _, _, err := a.connect(ctx)
	if err != nil {
		return err
	}
	defer s.close()
	r, err := s.audit.ResumeSealing(ctx, operator(*workspace))
	if err != nil {
		return err
	}
	if r.StoppedAt != nil {
		fmt.Fprintf(a.stdout, "problem:    %s\nstopped at: %s\nremembered: event %d, hash %s\n",
			r.Problem, r.StoppedAt.Format("2006-01-02T15:04:05Z07:00"), r.RememberedSeq, r.RememberedHash)
	} else {
		fmt.Fprintln(a.stdout, "problem:    none; sealing had not stopped")
	}
	fmt.Fprintf(a.stdout, "now:        event %d, hash %s\n", r.CurrentSeq, r.CurrentHash)
	fmt.Fprintln(a.stderr, "Sealing continues on the chain that the database has now. An audit.resumed event records this.")
	return nil
}

type stringList []string

func (l *stringList) String() string     { return strings.Join(*l, ",") }
func (l *stringList) Set(s string) error { *l = append(*l, s); return nil }

// receiptVerify needs neither a database nor a network.
func (a *app) receiptVerify(_ context.Context, args []string) error {
	fs := flag.NewFlagSet("receipt verify", flag.ContinueOnError)
	var keys stringList
	fs.Var(&keys, "public-key", "base64 Ed25519 key you trust, from public_key in /v2/audit/status; may be repeated, and adds to LF_TRUSTED_KEYS")
	files, err := a.parse(fs, args, 1)
	if err != nil {
		return err
	}
	trusted, err := parseKeys(keys)
	if err != nil {
		return fmt.Errorf("--public-key: %w", err)
	}
	fromEnv, err := parseKeys(splitList(a.getenv("LF_TRUSTED_KEYS")))
	if err != nil {
		return fmt.Errorf("LF_TRUSTED_KEYS: %w", err)
	}
	trusted = append(trusted, fromEnv...)
	var data []byte
	if files[0] == "-" {
		data, err = io.ReadAll(a.stdin)
	} else {
		data, err = os.ReadFile(files[0])
	}
	if err != nil {
		return err
	}
	receipts, err := splitReceipts(data)
	if err != nil {
		return err
	}
	failed := 0
	for i, raw := range receipts {
		r, err := checkReceipt(raw, trusted)
		if err != nil {
			failed++
			fmt.Fprintf(a.stdout, "receipt %d: NOT VERIFIED: %v\n", i+1, err)
			continue
		}
		fmt.Fprintf(a.stdout, "receipt %d: verified: event %s (%s) of %s at %s\n", i+1, r.Event.ID, r.Event.Type, r.Event.SubjectID, r.Event.OccurredAt.Format("2006-01-02T15:04:05Z07:00"))
		// What was verified, not the file's text, which could be laid out to mislead.
		fmt.Fprintf(a.stdout, "  by %s: %s\n", r.Event.ActorID, r.EventPayload)
	}
	if failed > 0 {
		if len(trusted) == 0 {
			fmt.Fprintln(a.stderr, "Neither --public-key nor LF_TRUSTED_KEYS was given, so no signature can be trusted.")
		}
		return fmt.Errorf("%d of %d receipt(s) failed", failed, len(receipts))
	}
	return nil
}

// splitReceipts accepts one receipt, a JSON list, or the API's {"data":[...]} response.
func splitReceipts(data []byte) ([]json.RawMessage, error) {
	data = bytes.TrimSpace(data)
	var list []json.RawMessage
	if bytes.HasPrefix(data, []byte("[")) {
		if err := json.Unmarshal(data, &list); err != nil {
			return nil, fmt.Errorf("the file is not valid JSON: %w", err)
		}
	} else {
		var page map[string]json.RawMessage
		if err := json.Unmarshal(data, &page); err != nil {
			return nil, fmt.Errorf("the file is not valid JSON: %w", err)
		}
		list = []json.RawMessage{data}
		if raw, ok := page["data"]; ok {
			for name := range page {
				if name != "data" && name != "next_cursor" {
					return nil, fmt.Errorf("the file has the unexpected field %q next to \"data\"", name)
				}
			}
			if err := json.Unmarshal(raw, &list); err != nil {
				return nil, fmt.Errorf("\"data\" is not a list of receipts: %w", err)
			}
		}
	}
	if len(list) == 0 {
		return nil, errors.New("the file has no receipts")
	}
	return list, nil
}
