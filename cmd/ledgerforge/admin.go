package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/strictjson"
)

// The command line has the database's credentials, so it acts as an operator.
func operator(workspaceID string) domain.Actor {
	return domain.Actor{Operator: true, WorkspaceID: workspaceID}
}

// IDs and keys go to stdout and explanations to stderr, so scripts can capture the result.

func (a *app) workspaceCreate(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("workspace create", flag.ContinueOnError)
	name := fs.String("name", "", "name of the workspace (required)")
	if _, err := a.parse(fs, args, 0); err != nil {
		return err
	}
	if *name == "" {
		return usageError("--name is required")
	}
	s, _, _, err := a.connect(ctx)
	if err != nil {
		return err
	}
	defer s.close()
	w, err := s.agents.CreateWorkspace(ctx, operator(""), *name, nil)
	if err != nil {
		return err
	}
	fmt.Fprintf(a.stderr, "Created workspace %q.\n", w.Name)
	fmt.Fprintln(a.stdout, w.ID)
	return nil
}

func (a *app) agentCreate(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("agent create", flag.ContinueOnError)
	workspace := fs.String("workspace", "", "workspace ID (required)")
	name := fs.String("name", "", "name of the agent (required)")
	kind := fs.String("kind", string(domain.PrincipalAgent), "agent, service or human")
	parent := fs.String("parent", "", "ID of the principal that delegates to it")
	scopes := fs.String("scopes", "ledger:read,transfers:read,transfers:write", "comma-separated scopes")
	policyFile := fs.String("policy", "", "JSON file with its policy document")
	expires := fs.Duration("expires-in", 0, "lifetime of the key, for example 720h; 0 means it does not expire")
	if _, err := a.parse(fs, args, 0); err != nil {
		return err
	}
	if *workspace == "" || *name == "" {
		return usageError("--workspace and --name are required")
	}
	if *expires < 0 {
		return usageError("--expires-in must not be negative")
	}
	in := domain.CreatePrincipal{Kind: domain.PrincipalKind(*kind), Name: *name, ParentID: *parent}
	for scope := range strings.SplitSeq(*scopes, ",") {
		if scope = strings.TrimSpace(scope); scope != "" {
			in.Scopes = append(in.Scopes, scope)
		}
	}
	if *policyFile != "" {
		data, err := os.ReadFile(*policyFile)
		if err != nil {
			return err
		}
		in.Policy = &domain.PolicyDocument{}
		if err := strictjson.Decode(data, in.Policy); err != nil {
			return fmt.Errorf("%s: %w", *policyFile, err)
		}
	}
	key := domain.CreateKey{Name: "created with the command line"}
	if *expires > 0 {
		at := time.Now().UTC().Add(*expires).Truncate(time.Second)
		key.ExpiresAt = &at
	}

	s, _, _, err := a.connect(ctx)
	if err != nil {
		return err
	}
	defer s.close()
	who := operator(*workspace)
	p, err := s.agents.CreatePrincipal(ctx, who, in)
	if err != nil {
		return err
	}
	k, err := s.agents.CreateKey(ctx, who, p.ID, key)
	if err != nil {
		return fmt.Errorf("%s was created, but its key was not: %w", p.ID, err)
	}
	fmt.Fprintf(a.stderr, "Created %s %s (%s).\n", p.Kind, p.ID, p.Name)
	if p.Kind == domain.PrincipalAgent && in.Policy == nil {
		fmt.Fprintln(a.stderr, "It cannot move money until it, or an agent above it, has a policy.")
	}
	fmt.Fprintln(a.stderr, "This is its key. It is not stored and cannot be shown again:")
	fmt.Fprintln(a.stdout, k.Secret)
	return nil
}

func printJSON(a *app, v any) error {
	enc := json.NewEncoder(a.stdout)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
