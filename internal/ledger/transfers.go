package ledger

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
)

func (s *Service) CreateTransfer(ctx context.Context, a domain.Actor, in domain.CreateTransfer) (domain.Transfer, bool, error) {
	out, replayed, err := s.create(ctx, a, []domain.CreateTransfer{in}, false)
	if err != nil {
		return domain.Transfer{}, false, err
	}
	return out[0], replayed[0], nil
}

func (s *Service) CreateBatch(ctx context.Context, a domain.Actor, in []domain.CreateTransfer) ([]domain.Transfer, error) {
	if len(in) == 0 || len(in) > maxBatch {
		return nil, domain.Invalid("a batch has 1 to %d transfers, got %d", maxBatch, len(in))
	}
	out, _, err := s.create(ctx, a, in, true)
	return out, err
}

// create makes every transfer or none. In a batch, errors carry the index of the failing item.
func (s *Service) create(ctx context.Context, a domain.Actor, in []domain.CreateTransfer, batch bool) ([]domain.Transfer, []bool, error) {
	if err := requireMover(a); err != nil {
		return nil, nil, err
	}
	index := func(i int) int {
		if batch {
			return i
		}
		return -1
	}
	requests := make([]domain.CreateTransfer, len(in))
	first := make(map[string]int, len(in))
	for i := range in {
		r, err := normalize(in[i])
		if err != nil {
			return nil, nil, atIndex(err, index(i))
		}
		if j, dup := first[r.Reference]; dup {
			return nil, nil, atIndex(domain.Invalid("reference %q is already used by item %d of this batch", r.Reference, j), i)
		}
		requests[i], first[r.Reference] = r, i
	}

	out, replayed := make([]domain.Transfer, len(in)), make([]bool, len(in))
	err := s.submit(ctx, a.WorkspaceID, func(tx pgx.Tx) error {
		found, err := lookup(ctx, tx, a.WorkspaceID, requests)
		if err != nil {
			return err
		}
		now := store.Now()
		clear(replayed)
		var drafts []*draft
		var positions []int
		for i, r := range requests {
			d, err := found.draft(a, r, now)
			if err != nil {
				return atIndex(err, index(i))
			}
			if prior, ok := found.transfers[r.Reference]; ok {
				if out[i], err = prior.replay(d.fingerprint); err != nil {
					return atIndex(err, index(i))
				}
				replayed[i] = true
				continue
			}
			if err := checkClock(r, now); err != nil {
				return atIndex(err, index(i))
			}
			d.index = index(i)
			drafts, positions = append(drafts, d), append(positions, i)
		}
		if err := s.perform(ctx, tx, a, drafts, now); err != nil {
			return err
		}
		for n, d := range drafts {
			out[positions[n]] = d.t
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return out, replayed, nil
}

// requireMover checks the caller may move money. A transfer always names the principal that
// started it, and a capture the one that made it, so a bare operator token has to act for someone.
func requireMover(a domain.Actor) error {
	if err := a.Require(domain.ScopeTransfersWrite); err != nil {
		return err
	}
	if a.Principal.ID == "" {
		return domain.Forbidden("an operator must act for a person to move money")
	}
	return nil
}

// errReferenceTaken means a concurrent request committed the same reference first.
var errReferenceTaken = errors.New("ledger: reference was taken concurrently")

// submit runs one creation transaction. When it loses a race for a reference it starts over,
// and the new attempt finds the winner's transfer and replays it. Both callers get one transfer.
func (s *Service) submit(ctx context.Context, workspaceID string, attempt func(pgx.Tx) error) error {
	for range 5 {
		err := s.write(ctx, workspaceID, attempt)
		if store.IsUnique(err, "transfers_workspace_id_reference_key") || errors.Is(err, errReferenceTaken) {
			continue
		}
		return s.recordRefusal(ctx, err)
	}
	return domain.E(http.StatusConflict, domain.CodeConflict, "the reference is in use by concurrent requests; try again")
}

// draft is a transfer being created or executed.
type draft struct {
	t           domain.Transfer
	legNos      []int
	fingerprint []byte
	index       int  // position in a batch, or -1
	stored      bool // the row exists already, because the transfer was scheduled
}

func (d *draft) scheduled() bool { return !d.stored && d.t.ExecuteAt != nil }

func (d *draft) request(a domain.Actor, now time.Time) domain.AdmissionRequest {
	return domain.AdmissionRequest{Actor: a, TransferID: d.t.ID, Reference: d.t.Reference, Legs: d.t.Legs, Intent: d.t.Intent, Now: now}
}

type accountRef struct{ id, asset string }

// lookupResult is what a creation needs to know before it takes any lock.
type lookupResult struct {
	transfers map[string]storedTransfer // by reference
	accounts  map[string]accountRef     // by ID and by "@code"
}

func lookup(ctx context.Context, tx pgx.Tx, workspaceID string, requests []domain.CreateTransfer) (lookupResult, error) {
	found := lookupResult{transfers: map[string]storedTransfer{}, accounts: map[string]accountRef{}}
	var references, ids []string
	codes := []string{}
	for _, r := range requests {
		references = append(references, r.Reference)
		for _, l := range r.Legs {
			for _, name := range []string{l.Source, l.Destination} {
				if code, ok := strings.CutPrefix(name, "@"); ok {
					codes = append(codes, code)
				} else {
					ids = append(ids, name)
				}
			}
		}
	}
	var batch pgx.Batch
	batch.Queue(selectTransfer+` WHERE t.workspace_id = $1 AND t.reference = ANY($2)`, workspaceID, references).
		Query(func(rows pgx.Rows) error {
			list, err := pgx.CollectRows(rows, scanStored)
			for _, t := range list {
				found.transfers[t.Reference] = t
			}
			return err
		})
	batch.Queue(`SELECT id, asset, code FROM lf.accounts WHERE workspace_id = $1 AND id = ANY($2)
		UNION ALL SELECT id, asset, code FROM lf.accounts WHERE workspace_id = $1 AND code = ANY($3)`, workspaceID, ids, codes).
		Query(func(rows pgx.Rows) error {
			var ref accountRef
			var code *string
			_, err := pgx.ForEachRow(rows, []any{&ref.id, &ref.asset, &code}, func() error {
				found.accounts[ref.id] = ref
				if code != nil {
					found.accounts["@"+*code] = ref
				}
				return nil
			})
			return err
		})
	return found, tx.SendBatch(ctx, &batch).Close()
}

// draft resolves a normalized request into the transfer it asks for.
func (f lookupResult) draft(a domain.Actor, in domain.CreateTransfer, now time.Time) (*draft, error) {
	d := newDraft(a, in.Reference, now)
	t := &d.t
	t.Kind, t.Mode, t.Description, t.Metadata = domain.TransferKindTransfer, in.Mode, in.Description, in.Metadata
	t.ExecuteAt, t.ExpiresAt = in.ExecuteAt, in.ExpiresAt
	t.Intent, t.IntentHash = in.Intent, hashIntent(in.Intent)
	switch {
	case in.EffectiveAt != nil:
		t.EffectiveAt = *in.EffectiveAt
	case in.ExecuteAt != nil:
		t.EffectiveAt = *in.ExecuteAt
	}
	for i, l := range in.Legs {
		source, ok := f.accounts[l.Source]
		if !ok {
			return nil, domain.NotFound("account", l.Source).With("leg", i)
		}
		destination, ok := f.accounts[l.Destination]
		if !ok {
			return nil, domain.NotFound("account", l.Destination).With("leg", i)
		}
		if source.id == destination.id {
			return nil, domain.Invalid("source and destination are the same account").With("leg", i)
		}
		for _, acc := range []accountRef{source, destination} {
			if acc.asset != l.Asset {
				return nil, domain.E(http.StatusUnprocessableEntity, domain.CodeAssetMismatch,
					"account %s holds %s, not %s", acc.id, acc.asset, l.Asset).
					With("account_id", acc.id).With("account_asset", acc.asset).With("asset", l.Asset).With("leg", i)
			}
		}
		t.Legs = append(t.Legs, domain.Leg{Source: source.id, Destination: destination.id, Asset: l.Asset, Amount: l.Amount})
		d.legNos = append(d.legNos, i)
	}
	d.fingerprint = fingerprint(t, nil)
	return d, nil
}

func newDraft(a domain.Actor, reference string, now time.Time) *draft {
	return &draft{index: -1, t: domain.Transfer{
		ID: store.NewID(store.PrefixTransfer), Reference: reference, InitiatedBy: a.Principal.ID,
		EffectiveAt: now, CreatedAt: now, UpdatedAt: now,
	}}
}

// fingerprint identifies the money a request asked to move. For a reversal it covers the
// requested leg amounts instead of the resulting legs: "everything left" resolves differently
// once the reversal has happened, and a retry must still match.
func fingerprint(t *domain.Transfer, reversal []domain.LegAmount) []byte {
	var p printer
	at := func(t *time.Time) string {
		if t == nil {
			return ""
		}
		return strconv.FormatInt(t.UnixMicro(), 10)
	}
	p.put("ledgerforge.transfer.v1", string(t.Kind), string(t.Mode), t.ReversesID, t.InitiatedBy, at(t.ExecuteAt), at(t.ExpiresAt))
	if t.Kind == domain.TransferKindReversal {
		p.putLegs(reversal)
	} else {
		for _, l := range t.Legs {
			p.put(l.Source, l.Destination, l.Asset, l.Amount.String())
		}
	}
	return p.sum()
}

// captureFingerprint identifies what a capture asked for. No legs means everything still held.
func captureFingerprint(in domain.CaptureTransfer) []byte {
	var p printer
	p.put("ledgerforge.capture.v1", strconv.FormatBool(in.KeepOpen))
	p.putLegs(in.Legs)
	return p.sum()
}

// printer hashes a list of fields, each preceded by its length so that no two lists collide.
type printer struct{ data []byte }

func (p *printer) put(fields ...string) {
	for _, f := range fields {
		p.data = binary.BigEndian.AppendUint64(p.data, uint64(len(f)))
		p.data = append(p.data, f...)
	}
}

func (p *printer) putLegs(legs []domain.LegAmount) {
	for _, l := range slices.SortedFunc(slices.Values(legs), func(a, b domain.LegAmount) int { return a.Leg - b.Leg }) {
		p.put(strconv.Itoa(l.Leg), l.Amount.String())
	}
}

func (p *printer) sum() []byte {
	sum := sha256.Sum256(p.data)
	return sum[:]
}

func hashIntent(i *domain.Intent) string {
	if i.Empty() {
		return ""
	}
	body, _ := json.Marshal(i) // three strings always encode
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// replay returns the original transfer to a request with the same details.
func (t storedTransfer) replay(fp []byte) (domain.Transfer, error) {
	if !slices.Equal(t.fingerprint, fp) {
		return domain.Transfer{}, domain.E(http.StatusConflict, domain.CodeReferenceConflict,
			"reference %q was already used for a transfer with different details", t.Reference).
			With("reference", t.Reference).With("transfer_id", t.ID)
	}
	return t.Transfer, nil
}
