package policy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
)

func windowKeys(principal, asset string) []usageKey {
	return []usageKey{{principal, asset, windowHour}, {principal, asset, windowDay}, {principal, asset, windowLifetime}}
}

// usageArrays turns keys into the columns of the policy_usage primary key.
func usageArrays(keys []usageKey, now time.Time) (principals, assets, kinds []string, starts []time.Time) {
	for _, k := range keys {
		principals, assets, kinds = append(principals, k.Principal), append(assets, k.Asset), append(kinds, k.Window)
		starts = append(starts, windowStart(k.Window, now))
	}
	return principals, assets, kinds, starts
}

// loadUsage reads what is used in the windows open at now. A missing row means nothing is used.
//
// With lock it first creates the missing rows, because the first transfer of a window would
// otherwise have nothing to lock and two of them could both take the whole budget. Both
// statements go through the rows in primary-key order. The second one is a new statement, so it
// sees rows that another transaction created and committed while the first one waited.
func loadUsage(ctx context.Context, q domain.Querier, ws string, keys []usageKey, now time.Time, lock bool) (map[usageKey]usageValue, error) {
	out := map[usageKey]usageValue{}
	if len(keys) == 0 {
		return out, nil
	}
	principals, assets, kinds, starts := usageArrays(keys, now)
	rowLock := ""
	if lock {
		rowLock = " FOR UPDATE OF u"
		if _, err := q.Exec(ctx, `INSERT INTO lf.policy_usage (workspace_id, principal_id, asset, window_kind, window_start)
			SELECT $1, k.p, k.a, k.w, k.s FROM unnest($2::text[], $3::text[], $4::text[], $5::timestamptz[]) AS k(p, a, w, s)
			ORDER BY k.p, k.a, k.w, k.s
			ON CONFLICT DO NOTHING`, ws, principals, assets, kinds, starts); err != nil {
			return nil, err
		}
	}
	rows, err := q.Query(ctx, `SELECT u.principal_id, u.asset, u.window_kind, u.used, u.transfers
		FROM lf.policy_usage u
		JOIN unnest($2::text[], $3::text[], $4::text[], $5::timestamptz[]) AS k(p, a, w, s)
		  ON u.principal_id = k.p AND u.asset = k.a AND u.window_kind = k.w AND u.window_start = k.s
		WHERE u.workspace_id = $1
		ORDER BY u.principal_id, u.asset, u.window_kind, u.window_start`+rowLock, ws, principals, assets, kinds, starts)
	if err != nil {
		return nil, err
	}
	var k usageKey
	var v usageValue
	_, err = pgx.ForEachRow(rows, []any{&k.Principal, &k.Asset, &k.Window, &v.Used, &v.Transfers}, func() error {
		out[k] = v
		return nil
	})
	return out, err
}

// decide loads the input of evaluate and runs it. Preview and Admit differ only in lock, so a
// preview applies exactly the rules of the real decision.
func decide(ctx context.Context, q domain.Querier, req domain.AdmissionRequest, lock bool) (evaluation, domain.PolicyOutcome, error) {
	in := evaluation{Operator: req.Actor.Operator, Legs: req.Legs, Intent: req.Intent, Now: req.Now}
	if in.Now.IsZero() {
		in.Now = store.Now()
	}
	if len(req.Legs) == 0 {
		return in, domain.PolicyOutcome{}, domain.Invalid("a transfer needs at least one leg")
	}
	for _, leg := range req.Legs {
		if leg.Amount.Sign() <= 0 { // a negative leg would hide spending in the total
			return in, domain.PolicyOutcome{}, domain.Invalid("transfer amounts must be greater than zero")
		}
	}
	ws, id := req.Actor.WorkspaceID, req.Actor.Principal.ID
	if id == "" { // admissions and transfers belong to a principal, so an operator has to name one
		return in, domain.PolicyOutcome{}, domain.Invalid("moving money needs a principal; an operator must act as a person")
	}
	fam, err := loadFamily(ctx, q, ws, lock, id)
	if err != nil {
		return in, domain.PolicyOutcome{}, err
	}
	in.Workspace, in.Path = fam.workspace, fam.path(id)
	if in.Operator {
		return in, evaluate(in), nil
	}
	if err := loadRuleInput(ctx, q, ws, &in); err != nil {
		return in, domain.PolicyOutcome{}, err
	}
	if in.Usage, err = loadUsage(ctx, q, ws, in.chargeKeys(), in.Now, lock); err != nil {
		return in, domain.PolicyOutcome{}, err
	}
	out, err := in.explained(ctx, q, ws)
	return in, out, err
}

// explained evaluates and, unless the transfer is simply allowed, loads what the message needs:
// allowed transfers do not pay for that query. A refusal also gets the policy version in force.
func (in evaluation) explained(ctx context.Context, q domain.Querier, ws string) (domain.PolicyOutcome, error) {
	out := evaluate(in)
	if out.Decision == domain.DecisionAllowed {
		return out, nil
	}
	var assets []string
	for _, t := range totals(in.Legs) {
		assets = append(assets, t.Asset)
	}
	var err error
	if in.Scales, err = loadScales(ctx, q, ws, assets); err != nil {
		return out, err
	}
	if out = evaluate(in); out.Decision == domain.DecisionDenied {
		out.Details["policy_version"] = in.version()
	}
	return out, nil
}

// loadRuleInput loads the ledgers of the accounts involved, if any policy restricts by ledger.
func loadRuleInput(ctx context.Context, q domain.Querier, ws string, in *evaluation) (err error) {
	needed := false
	for _, n := range in.Path {
		needed = needed || n.Policy != nil && len(n.Policy.Document.SourceLedgers)+len(n.Policy.Document.DestinationLedgers) > 0
	}
	if !needed {
		return nil
	}
	var accounts []string
	for _, leg := range in.Legs {
		accounts = append(accounts, leg.Source, leg.Destination)
	}
	in.Ledgers, err = accountLedgers(ctx, q, ws, accounts)
	return err
}

// chargeKeys lists the windows a transfer is charged to: every principal on the path, with or
// without a policy of its own. A path without any policy has no budget, so nothing is charged
// and unrestricted services do not queue for one row.
func (in evaluation) chargeKeys() []usageKey {
	if in.Operator || !hasPolicy(in.Path) {
		return nil
	}
	var keys []usageKey
	for _, n := range in.Path {
		for _, t := range totals(in.Legs) {
			keys = append(keys, windowKeys(n.Principal.ID, t.Asset)...)
		}
	}
	return keys
}

// version is the version of the policy closest to the requester, or 0 without one.
func (in evaluation) version() int64 {
	for i := len(in.Path) - 1; i >= 0; i-- {
		if in.Path[i].Policy != nil {
			return in.Path[i].Policy.Version
		}
	}
	return 0
}

func (s *Service) Preview(ctx context.Context, q domain.Querier, req domain.AdmissionRequest) (domain.PolicyOutcome, error) {
	_, out, err := decide(ctx, q, req, false)
	return out, err
}

// refusal turns a denied outcome into the error a client sees.
func refusal(out domain.PolicyOutcome) *domain.Error {
	err := domain.Denied(out.Code, "%s", out.Message)
	err.Details = out.Details
	return err
}

func (s *Service) Admit(ctx context.Context, tx pgx.Tx, req domain.AdmissionRequest) (domain.Admission, error) {
	in, out, err := decide(ctx, tx, req, true)
	if err != nil {
		return domain.Admission{}, err
	}
	if out.Decision == domain.DecisionDenied {
		return domain.Admission{}, refusal(out)
	}
	adm := domain.Admission{
		ID: store.NewID(store.PrefixAdmission), PrincipalID: req.Actor.Principal.ID, TransferID: req.TransferID,
		Reference: req.Reference, Decision: out.Decision, Code: out.Code, Details: out.Details,
		PolicyVersion: in.version(), CreatedAt: store.Now(),
	}
	if out.Decision == domain.DecisionApprovalRequired {
		until := in.Now.Add(time.Duration(out.Details["approval_ttl_seconds"].(int64)) * time.Second)
		adm.ApprovalUntil = &until
	}
	ws := req.Actor.WorkspaceID
	if err := insertAdmission(ctx, tx, ws, adm); err != nil {
		return domain.Admission{}, err
	}
	return adm, charge(ctx, tx, ws, adm.ID, in)
}

func insertAdmission(ctx context.Context, tx pgx.Tx, ws string, adm domain.Admission) error {
	details := adm.Details
	if details == nil {
		details = map[string]any{}
	}
	body, err := toJSON(details)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO lf.admissions (id, workspace_id, principal_id, transfer_id, reference, decision, code, details, policy_version, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8::text::jsonb, $9, $10)`,
		adm.ID, ws, adm.PrincipalID, nullable(adm.TransferID), adm.Reference, adm.Decision, nullable(string(adm.Code)), body, adm.PolicyVersion, adm.CreatedAt)
	return err
}

// charge adds the transfer to every window, whose rows loadUsage has locked, and records what
// was charged so that Release can undo exactly that.
func charge(ctx context.Context, tx pgx.Tx, ws, admissionID string, in evaluation) error {
	keys := in.chargeKeys()
	if len(keys) == 0 {
		return nil
	}
	sums := map[string]domain.Amount{}
	for _, t := range totals(in.Legs) {
		sums[t.Asset] = t.Total
	}
	var amounts []string
	for _, k := range keys {
		amounts = append(amounts, sums[k.Asset].String())
	}
	principals, assets, kinds, starts := usageArrays(keys, in.Now)
	tag, err := tx.Exec(ctx, `UPDATE lf.policy_usage u SET used = u.used + k.amount::numeric, transfers = u.transfers + 1
		FROM unnest($2::text[], $3::text[], $4::text[], $5::timestamptz[], $6::text[]) AS k(p, a, w, s, amount)
		WHERE u.workspace_id = $1 AND u.principal_id = k.p AND u.asset = k.a AND u.window_kind = k.w AND u.window_start = k.s`,
		ws, principals, assets, kinds, starts, amounts)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != int64(len(keys)) {
		return fmt.Errorf("charged %d of %d budget windows", tag.RowsAffected(), len(keys))
	}
	_, err = tx.Exec(ctx, `INSERT INTO lf.admission_charges (workspace_id, admission_id, principal_id, asset, amount, transfers, hour_start, day_start)
		SELECT $1, $2, k.p, k.a, k.amount::numeric, 1, $6, $7
		FROM unnest($3::text[], $4::text[], $5::text[]) AS k(p, a, amount) GROUP BY k.p, k.a, k.amount`,
		ws, admissionID, principals, assets, amounts, windowStart(windowHour, in.Now), windowStart(windowDay, in.Now))
	return err
}

func (s *Service) OpenApproval(ctx context.Context, tx pgx.Tx, adm domain.Admission, transferID string) (domain.Approval, error) {
	now := store.Now()
	until := now.Add(defaultApprovalTTL)
	if adm.ApprovalUntil != nil {
		until = adm.ApprovalUntil.UTC().Truncate(time.Microsecond)
	}
	out := domain.Approval{
		ID: store.NewID(store.PrefixApproval), TransferID: transferID, AdmissionID: adm.ID, RequestedBy: adm.PrincipalID,
		Status: domain.ApprovalPending, Trigger: adm.Details, ExpiresAt: &until, CreatedAt: now,
	}
	if out.Trigger == nil {
		out.Trigger = map[string]any{}
	}
	body, err := toJSON(out.Trigger)
	if err != nil {
		return out, err
	}
	var ws string
	err = tx.QueryRow(ctx, `INSERT INTO lf.approvals (id, workspace_id, transfer_id, admission_id, requested_by, trigger, expires_at, created_at)
		SELECT $1, m.workspace_id, $2, m.id, m.principal_id, $4::text::jsonb, $5, $6 FROM lf.admissions m WHERE m.id = $3
		RETURNING workspace_id`, out.ID, transferID, adm.ID, body, until, now).Scan(&ws)
	if err != nil {
		return out, fmt.Errorf("open approval: %w", err)
	}
	_, err = store.Append(ctx, tx, ws, store.EventApprovalRequested, out.ID, out.RequestedBy, out)
	return out, err
}

// RecordDenial writes even if the client has gone away, because a refusal must leave a trace.
func (s *Service) RecordDenial(ctx context.Context, req domain.AdmissionRequest, denial *domain.Error) error {
	return s.recordDenial(ctx, req, req.Actor.Principal.ID, denial)
}

// recordDenial records a refusal against principalID, which for an approval can differ from the
// actor. An operator without a principal gets the event only: an admission needs a principal.
func (s *Service) recordDenial(ctx context.Context, req domain.AdmissionRequest, principalID string, denial *domain.Error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	adm := domain.Admission{
		ID: store.NewID(store.PrefixAdmission), PrincipalID: principalID, Reference: req.Reference,
		Decision: domain.DecisionDenied, Code: denial.Code, Details: denial.Details, CreatedAt: store.Now(),
	}
	if v, ok := denial.Details["policy_version"].(int64); ok {
		adm.PolicyVersion = v
	}
	return s.write(ctx, req.Actor, func(tx pgx.Tx) error {
		// The refused transfer was rolled back, so name it only if it exists, as for a capture.
		err := tx.QueryRow(ctx, `SELECT id FROM lf.transfers WHERE workspace_id = $1 AND id = $2`, req.Actor.WorkspaceID, req.TransferID).Scan(&adm.TransferID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		subject := principalID
		if principalID == "" {
			subject = actorID(req.Actor)
		} else if err := insertAdmission(ctx, tx, req.Actor.WorkspaceID, adm); err != nil {
			return err
		}
		_, err = store.Append(ctx, tx, req.Actor.WorkspaceID, store.EventPolicyDenied, subject, actorID(req.Actor), adm)
		return err
	})
}

func (s *Service) CheckSettle(ctx context.Context, tx pgx.Tx, transfer domain.Transfer, actor domain.Actor) error {
	ws := actor.WorkspaceID
	fam, err := loadFamily(ctx, tx, ws, true, transfer.InitiatedBy, callerID(actor))
	if err != nil {
		return err
	}
	if out := blocked(fam.workspace, fam.path(transfer.InitiatedBy)); out != nil {
		return refusal(*out)
	}
	if out := pathBlocked(fam.path(callerID(actor))); out != nil {
		return refusal(*out)
	}
	// The caller holds the transfer lock, which every change of its approval needs too.
	var approval string
	err = tx.QueryRow(ctx, `SELECT id FROM lf.approvals WHERE workspace_id = $1 AND transfer_id = $2 AND status = 'pending'`, ws, transfer.ID).Scan(&approval)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return domain.Denied(domain.CodePolicyApprovalPending, "transfer %s is still waiting for approval", transfer.ID).
		With("approval_id", approval).With("rule", "approval_above")
}

type chargeRow struct {
	workspace, principal, asset string
	amount, released            domain.Amount
	hour, day                   time.Time
}

// Release returns budget to the windows it was charged to, even if they have closed since. It
// passes no gate: releasing funds must work during a freeze or halt.
func (s *Service) Release(ctx context.Context, tx pgx.Tx, transfer domain.Transfer, released map[string]domain.Amount, final bool) error {
	if transfer.AdmissionID == "" {
		return nil
	}
	// The transfer lock serializes releases of one transfer, so the charges need no lock.
	rows, err := tx.Query(ctx, `SELECT workspace_id, principal_id, asset, amount, released, hour_start, day_start
		FROM lf.admission_charges WHERE admission_id = $1`, transfer.AdmissionID)
	if err != nil {
		return err
	}
	charges, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (c chargeRow, err error) {
		return c, row.Scan(&c.workspace, &c.principal, &c.asset, &c.amount, &c.released, &c.hour, &c.day)
	})
	if err != nil || len(charges) == 0 {
		return err
	}
	// Whatever was not released was captured, so a full release means no capture ever happened.
	untouched, any := true, false
	for i, c := range charges {
		back := released[c.asset]
		charges[i].released = c.released.Add(back)
		if back.Sign() < 0 || charges[i].released.Cmp(c.amount) > 0 {
			return fmt.Errorf("release %s %s of transfer %s: %s of %s was already released", back, c.asset, transfer.ID, c.released, c.amount)
		}
		any = any || back.Sign() > 0
		untouched = untouched && charges[i].released.Cmp(c.amount) == 0
	}
	count := 0
	if final && untouched && any { // a repeated call releases nothing, so it returns no count either
		count = 1
	}
	var principals, assets, kinds, amounts, chargePrincipals, chargeAssets, chargeAmounts []string
	var starts []time.Time
	for _, c := range charges {
		back := released[c.asset]
		if back.IsZero() && count == 0 {
			continue
		}
		chargePrincipals, chargeAssets, chargeAmounts = append(chargePrincipals, c.principal), append(chargeAssets, c.asset), append(chargeAmounts, back.String())
		for _, w := range []struct {
			kind  string
			start time.Time
		}{{windowHour, c.hour}, {windowDay, c.day}, {windowLifetime, windowStart(windowLifetime, c.day)}} {
			principals, assets, kinds = append(principals, c.principal), append(assets, c.asset), append(kinds, w.kind)
			starts, amounts = append(starts, w.start), append(amounts, back.String())
		}
	}
	if len(principals) == 0 {
		return nil
	}
	const windows = ` unnest($2::text[], $3::text[], $4::text[], $5::timestamptz[]`
	const match = ` u.workspace_id = $1 AND u.principal_id = k.p AND u.asset = k.a AND u.window_kind = k.w AND u.window_start = k.s`
	ws := charges[0].workspace
	if _, err := tx.Exec(ctx, `SELECT 1 FROM lf.policy_usage u JOIN`+windows+`) AS k(p, a, w, s) ON`+match+`
		ORDER BY u.principal_id, u.asset, u.window_kind, u.window_start FOR UPDATE OF u`, ws, principals, assets, kinds, starts); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE lf.policy_usage u SET used = u.used - k.amount::numeric, transfers = u.transfers - $7
		FROM`+windows+`, $6::text[]) AS k(p, a, w, s, amount) WHERE`+match, ws, principals, assets, kinds, starts, amounts, count); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE lf.admission_charges c SET released = c.released + k.amount::numeric
		FROM unnest($2::text[], $3::text[], $4::text[]) AS k(p, a, amount)
		WHERE c.admission_id = $1 AND c.principal_id = k.p AND c.asset = k.a`, transfer.AdmissionID, chargePrincipals, chargeAssets, chargeAmounts)
	return err
}

func (s *Service) ListAdmissions(ctx context.Context, a domain.Actor, f domain.AdmissionFilter) (domain.Page[domain.Admission], error) {
	var out domain.Page[domain.Admission]
	size := f.Size()
	err := s.read(ctx, a, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, subtreeCTE+`
			SELECT m.id, m.principal_id, COALESCE(m.transfer_id, ''), m.reference, m.decision, COALESCE(m.code, ''), m.details,
				m.policy_version, COALESCE(v.id, ''), v.expires_at, m.created_at
			FROM lf.admissions m LEFT JOIN lf.approvals v ON v.transfer_id = m.transfer_id AND v.admission_id = m.id
			WHERE m.workspace_id = $1 AND ($2 = '' OR m.principal_id IN (SELECT id FROM subtree))
			  AND ($3 = '' OR m.principal_id = $3) AND ($4 = '' OR m.decision = $4) AND ($5 = '' OR m.id < $5)
			ORDER BY m.id DESC LIMIT $6`,
			a.WorkspaceID, visibleTo(a, domain.ScopeAgentsRead), f.PrincipalID, string(f.Decision), f.Cursor, size+1)
		if err != nil {
			return err
		}
		list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (m domain.Admission, err error) {
			var details json.RawMessage
			if err := row.Scan(&m.ID, &m.PrincipalID, &m.TransferID, &m.Reference, &m.Decision, &m.Code, &details,
				&m.PolicyVersion, &m.ApprovalID, &m.ApprovalUntil, &m.CreatedAt); err != nil {
				return m, err
			}
			return m, json.Unmarshal(details, &m.Details)
		})
		out = page(list, size, func(m domain.Admission) string { return m.ID })
		return err
	})
	return out, err
}
