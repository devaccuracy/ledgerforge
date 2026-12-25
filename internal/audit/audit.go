// Package audit seals the event journal into a hash chain, verifies the whole ledger against
// it, and issues receipts. The chain is tamper-evident, not tamper-proof: someone who can
// rewrite the whole database can also rewrite the chain, unless a checkpoint was kept elsewhere.
package audit

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/proof"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
)

type Service struct {
	db        *store.DB
	signer    *proof.Signer
	trusted   []ed25519.PublicKey
	memory    memory
	verifying slots
}

var _ domain.AuditService = (*Service)(nil)

// New returns the audit service. Without a signer, checkpoints are not signed.
func New(db *store.DB, signer *proof.Signer) *Service {
	s := &Service{db: db, signer: signer}
	if signer != nil {
		s.trusted = append(s.trusted, signer.PublicKey())
	}
	return s
}

// Trust adds public keys whose signatures Verify accepts, such as a key retired by rotation.
// Call it before the service is used.
func (s *Service) Trust(keys ...ed25519.PublicKey) { s.trusted = append(s.trusted, keys...) }

const eventColumns = `id, type, subject_type, subject_id, actor_id, payload::text, occurred_at, seq, prev_hash, hash`

func scanEvent(row pgx.Row) (domain.Event, error) {
	var ev domain.Event
	var payload string
	var prev, hash []byte
	err := row.Scan(&ev.ID, &ev.Type, &ev.SubjectType, &ev.SubjectID, &ev.ActorID, &payload, &ev.OccurredAt, &ev.Seq, &prev, &hash)
	ev.Payload, ev.OccurredAt = []byte(payload), ev.OccurredAt.UTC()
	ev.PrevHash, ev.Hash = hex.EncodeToString(prev), hex.EncodeToString(hash)
	return ev, err
}

const checkpointColumns = `workspace_id, from_seq, to_seq, merkle_root, head_hash, coalesce(key_id, ''), signature, created_at`

func scanCheckpoint(row pgx.Row) (domain.Checkpoint, error) {
	var cp domain.Checkpoint
	var root, head, sig []byte
	err := row.Scan(&cp.WorkspaceID, &cp.FromSeq, &cp.ToSeq, &root, &head, &cp.KeyID, &sig, &cp.CreatedAt)
	fillCheckpoint(&cp, root, head, sig)
	return cp, err
}

func (s *Service) ListEvents(ctx context.Context, a domain.Actor, f domain.EventFilter) (domain.Page[domain.Event], error) {
	page := domain.Page[domain.Event]{Data: []domain.Event{}}
	if err := a.Require(domain.ScopeAuditRead); err != nil {
		return page, err
	}
	exact, prefix := f.Type, ""
	if p, ok := strings.CutSuffix(f.Type, ".*"); ok {
		exact, prefix = "", p+"."
	}
	size := f.Size()
	err := s.db.ReadWorkspace(ctx, a.WorkspaceID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+eventColumns+` FROM lf.events
			WHERE workspace_id = $1 AND ($2 = '' OR id < $2) AND ($3 = '' OR type = $3)
			  AND ($4 = '' OR starts_with(type, $4)) AND ($5 = '' OR subject_id = $5) AND ($6 = '' OR actor_id = $6)
			ORDER BY id DESC LIMIT $7`,
			a.WorkspaceID, f.Cursor, exact, prefix, f.SubjectID, f.ActorID, size+1)
		if err != nil {
			return err
		}
		page.Data, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (domain.Event, error) { return scanEvent(r) })
		return err
	})
	if err != nil {
		return page, wrap(err)
	}
	if len(page.Data) > size {
		page.Data = page.Data[:size]
		page.NextCursor = page.Data[size-1].ID
	}
	return page, nil
}

func (s *Service) ListCheckpoints(ctx context.Context, a domain.Actor, o domain.ListOptions) (domain.Page[domain.Checkpoint], error) {
	page := domain.Page[domain.Checkpoint]{Data: []domain.Checkpoint{}}
	if err := a.Require(domain.ScopeAuditRead); err != nil {
		return page, err
	}
	var before *int64
	if o.Cursor != "" {
		seq, err := strconv.ParseInt(o.Cursor, 10, 64)
		if err != nil {
			return page, domain.Invalid("cursor is not valid")
		}
		before = &seq
	}
	size := o.Size()
	err := s.db.ReadWorkspace(ctx, a.WorkspaceID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+checkpointColumns+` FROM lf.checkpoints
			WHERE workspace_id = $1 AND ($2::bigint IS NULL OR to_seq < $2) ORDER BY to_seq DESC LIMIT $3`,
			a.WorkspaceID, before, size+1)
		if err != nil {
			return err
		}
		page.Data, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (domain.Checkpoint, error) { return scanCheckpoint(r) })
		return err
	})
	if err != nil {
		return page, wrap(err)
	}
	if len(page.Data) > size {
		page.Data = page.Data[:size]
		page.NextCursor = strconv.FormatInt(page.Data[size-1].ToSeq, 10)
	}
	return page, nil
}

// waitingLong is when unsealed events need an explanation. Sealing normally takes a second.
const waitingLong = 30 * time.Second

func (s *Service) Status(ctx context.Context, a domain.Actor) (domain.AuditStatus, error) {
	var st domain.AuditStatus
	if err := a.Require(domain.ScopeAuditRead); err != nil {
		return st, err
	}
	// Read before the snapshot starts: a chain sealed further in between is no sign of a change,
	// while a head newer than the snapshot would look like one.
	known := s.memory.get(a.WorkspaceID)
	err := s.db.ReadWorkspace(ctx, a.WorkspaceID, func(tx pgx.Tx) error {
		st = domain.AuditStatus{}
		var oldest *time.Time
		head, err := readHead(ctx, tx, a.WorkspaceID)
		if err != nil {
			return err
		}
		if head.seq > 0 {
			st.SealedSeq, st.HeadHash = head.seq, head.hash.String()
		}
		if st.SealingStopped, err = checkHead(ctx, tx, a.WorkspaceID, known, head); err != nil {
			return err
		}
		if st.SealingStopped == "" {
			if st.SealingStopped, err = readStop(ctx, tx, a.WorkspaceID); err != nil {
				return err
			}
		}
		if err := tx.QueryRow(ctx, `SELECT count(*), min(occurred_at) FROM lf.events WHERE workspace_id = $1 AND seq IS NULL`,
			a.WorkspaceID).Scan(&st.Unsealed, &oldest); err != nil {
			return err
		}
		if oldest != nil {
			utc := oldest.UTC()
			st.OldestUnsealed = &utc
		}
		cp, err := scanCheckpoint(tx.QueryRow(ctx, `SELECT `+checkpointColumns+` FROM lf.checkpoints
			WHERE workspace_id = $1 ORDER BY to_seq DESC LIMIT 1`, a.WorkspaceID))
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		st.LastCheckpoint = &cp
		if st.SealingStopped == "" && cp.Signature != "" && oldest != nil && time.Since(*oldest) > waitingLong {
			st.SealingWaits = "events have waited longer than usual. The checkpoints of this workspace are signed, so only a server " +
				"that runs the workers and has LF_SIGNING_KEY can seal more; check that one is running"
		}
		return err
	})
	if s.signer != nil {
		st.SigningKeyID, st.PublicKey = s.signer.KeyID(), proof.EncodePublicKey(s.signer.PublicKey())
	}
	return st, wrap(err)
}

// A receipt carries its payload twice, so a response can reach about twice maxReceiptBytes.
const (
	maxReceipts     = 200
	maxReceiptBytes = 4 << 20

	transferEvents = `workspace_id = $1 AND ((subject_type = 'transfer' AND subject_id = $2)
		OR (subject_type = 'approval' AND subject_id IN (SELECT id FROM lf.approvals WHERE workspace_id = $1 AND transfer_id = $2)))`
)

func (s *Service) TransferReceipts(ctx context.Context, a domain.Actor, transferID string) ([]domain.Receipt, error) {
	if err := a.Require(domain.ScopeAuditRead); err != nil {
		return nil, err
	}
	var receipts []domain.Receipt
	err := s.db.ReadWorkspace(ctx, a.WorkspaceID, func(tx pgx.Tx) error {
		receipts = []domain.Receipt{}
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM lf.transfers WHERE workspace_id = $1 AND id = $2)`,
			a.WorkspaceID, transferID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return domain.NotFound("transfer", transferID)
		}
		var count, size int64
		if err := tx.QueryRow(ctx, `SELECT count(*), coalesce(sum(octet_length(payload::text)), 0) FROM lf.events WHERE `+transferEvents,
			a.WorkspaceID, transferID).Scan(&count, &size); err != nil {
			return err
		}
		if count > maxReceipts || size > maxReceiptBytes {
			return domain.E(http.StatusRequestEntityTooLarge, domain.CodePayloadTooLarge,
				"this transfer has %d events with %d bytes, more than the %d events or %d bytes that fit in one response; "+
					"use `ledgerforge audit export` for its events and checkpoints, and `ledgerforge verify` to check them",
				count, size, maxReceipts, maxReceiptBytes).With("events", count).With("bytes", size)
		}
		rows, err := tx.Query(ctx, `SELECT `+eventColumns+` FROM lf.events WHERE `+transferEvents+` ORDER BY seq`, a.WorkspaceID, transferID)
		if err != nil {
			return err
		}
		events, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (domain.Event, error) { return scanEvent(r) })
		if err != nil {
			return err
		}
		pending := 0
		for _, ev := range events {
			if ev.Seq == nil {
				pending++
			}
		}
		if pending > 0 {
			return domain.E(http.StatusConflict, domain.CodeInvalidState,
				"%d events of this transfer are not sealed yet; try again in a few seconds", pending).With("pending", pending)
		}
		var cp domain.Checkpoint
		var hashes []proof.Hash
		for _, ev := range events {
			if len(hashes) == 0 || *ev.Seq > cp.ToSeq {
				if cp, hashes, err = loadBatch(ctx, tx, a.WorkspaceID, *ev.Seq); err != nil {
					return err
				}
			}
			index := *ev.Seq - cp.FromSeq
			if index < 0 || int64(len(hashes)) != cp.ToSeq-cp.FromSeq+1 {
				return damaged(ev)
			}
			r := proof.NewReceipt(ev, ev.Payload, hashes, int(index), cp)
			// Never hand out a receipt that its holder will find broken.
			if err := proof.VerifyReceipt(r, s.trusted); err != nil && !errors.Is(err, proof.ErrUnsigned) && !errors.Is(err, proof.ErrUntrustedKey) {
				return damaged(ev)
			}
			receipts = append(receipts, r)
		}
		return nil
	})
	if err != nil {
		return nil, wrap(err)
	}
	return receipts, nil
}

func damaged(ev domain.Event) error {
	return domain.E(http.StatusConflict, domain.CodeInvalidState,
		"event %s does not match the audit chain, so it has no valid receipt; run a verification", ev.ID).With("event_id", ev.ID)
}

// loadBatch returns the checkpoint covering seq and the hashes of all its events.
func loadBatch(ctx context.Context, tx pgx.Tx, workspaceID string, seq int64) (domain.Checkpoint, []proof.Hash, error) {
	cp, err := scanCheckpoint(tx.QueryRow(ctx, `SELECT `+checkpointColumns+` FROM lf.checkpoints
		WHERE workspace_id = $1 AND to_seq >= $2 ORDER BY to_seq LIMIT 1`, workspaceID, seq))
	if errors.Is(err, pgx.ErrNoRows) {
		return cp, nil, domain.E(http.StatusConflict, domain.CodeInvalidState, "event %d has no checkpoint; run a verification", seq)
	}
	if err != nil {
		return cp, nil, err
	}
	rows, err := tx.Query(ctx, `SELECT hash FROM lf.events WHERE workspace_id = $1 AND seq BETWEEN $2 AND $3 ORDER BY seq`,
		workspaceID, cp.FromSeq, cp.ToSeq)
	if err != nil {
		return cp, nil, err
	}
	hashes, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (h proof.Hash, err error) {
		var b []byte
		err = r.Scan(&b)
		copy(h[:], b)
		return h, err
	})
	return cp, hashes, err
}

// wrap keeps client-safe errors and hides the rest.
func wrap(err error) error {
	if err == nil {
		return nil
	}
	return domain.AsError(err)
}
