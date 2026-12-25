package audit

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/proof"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
)

const (
	defaultBatch = 1000
	maxBatch     = 10_000
)

// Seal chains unsealed events of every workspace, at most batch per transaction and
// checkpoint, and returns how many it sealed. Workspaces take turns, so a large backlog in one
// does not delay the rest, and a failure in one does not stop the others.
func (s *Service) Seal(ctx context.Context, batch int) (int, error) {
	if batch <= 0 {
		batch = defaultBatch
	}
	batch = min(batch, maxBatch)

	// Jumps from workspace to workspace in the partial index instead of reading the backlog.
	rows, err := s.db.Pool.Query(ctx, `WITH RECURSIVE w AS (
			(SELECT workspace_id FROM lf.events WHERE seq IS NULL ORDER BY workspace_id LIMIT 1)
			UNION ALL
			SELECT (SELECT e.workspace_id FROM lf.events e WHERE e.seq IS NULL AND e.workspace_id > w.workspace_id
			        ORDER BY e.workspace_id LIMIT 1) FROM w WHERE w.workspace_id IS NOT NULL)
		SELECT workspace_id FROM w WHERE workspace_id IS NOT NULL`)
	if err != nil {
		return 0, fmt.Errorf("find unsealed events: %w", err)
	}
	queue, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, fmt.Errorf("find unsealed events: %w", err)
	}
	total := 0
	var failures []error
	for len(queue) > 0 {
		var again []string
		for _, ws := range queue {
			if err := ctx.Err(); err != nil {
				return total, errors.Join(append(failures, err)...)
			}
			n, err := s.sealBatch(ctx, ws, batch)
			total += n
			if err != nil {
				failures = append(failures, fmt.Errorf("seal workspace %s: %w", ws, err))
			} else if n == batch {
				again = append(again, ws)
			}
		}
		queue = again
	}
	return total, errors.Join(failures...)
}

// sealBatch seals the oldest unsealed events of one workspace. "Unsealed" is a property of the
// row and not a position, so an event that commits late with an older id is simply picked up
// by a later batch.
func (s *Service) sealBatch(ctx context.Context, ws string, batch int) (sealed int, err error) {
	err = s.db.InSystem(ctx, func(tx pgx.Tx) error {
		sealed = 0
		// The lock is taken in its own statement: under READ COMMITTED the next statement then
		// sees everything the previous holder committed.
		var locked bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended('lf_seal:' || $1, 0))`, ws).Scan(&locked); err != nil {
			return err
		}
		if !locked {
			return nil // another process is sealing this workspace
		}
		var seq int64
		var prev proof.Hash
		var head []byte
		err := tx.QueryRow(ctx, `SELECT seq, hash FROM lf.chain_heads WHERE workspace_id = $1`, ws).Scan(&seq, &head)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil && copy(prev[:], head) != len(prev) {
			return fmt.Errorf("the chain head is damaged")
		}
		rows, err := tx.Query(ctx, `SELECT `+eventColumns+` FROM lf.events
			WHERE workspace_id = $1 AND seq IS NULL ORDER BY id LIMIT $2`, ws, batch)
		if err != nil {
			return err
		}
		from := seq + 1
		var ids []string
		var seqs []int64
		var prevs, hashes [][]byte
		var leaves []proof.Hash
		for rows.Next() {
			ev, err := scanEvent(rows)
			if err != nil {
				rows.Close()
				return err
			}
			seq++
			hash := proof.EventHash(ws, seq, prev, ev, ev.Payload)
			ids, seqs = append(ids, ev.ID), append(seqs, seq)
			prevs, hashes = append(prevs, bytes.Clone(prev[:])), append(hashes, hash[:])
			leaves = append(leaves, hash)
			prev = hash
		}
		if err := rows.Err(); err != nil || len(ids) == 0 {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE lf.events e SET seq = u.seq, prev_hash = u.prev, hash = u.hash
			FROM unnest($1::text[], $2::bigint[], $3::bytea[], $4::bytea[]) AS u(id, seq, prev, hash)
			WHERE e.id = u.id AND e.workspace_id = $5 AND e.seq IS NULL`, ids, seqs, prevs, hashes, ws)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != int64(len(ids)) {
			return fmt.Errorf("sealed %d of %d events", tag.RowsAffected(), len(ids))
		}
		cp := domain.Checkpoint{
			WorkspaceID: ws, FromSeq: from, ToSeq: seq,
			MerkleRoot: proof.MerkleRoot(leaves).String(), HeadHash: prev.String(), CreatedAt: store.Now(),
		}
		if s.signer != nil {
			if err := s.signer.Sign(&cp); err != nil {
				return err
			}
		}
		if err := insertCheckpoint(ctx, tx, cp); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO lf.chain_heads (workspace_id, seq, hash) VALUES ($1, $2, $3)
			ON CONFLICT (workspace_id) DO UPDATE SET seq = EXCLUDED.seq, hash = EXCLUDED.hash`, ws, seq, prev[:]); err != nil {
			return err
		}
		sealed = len(ids)
		return nil
	})
	if err != nil {
		return 0, err
	}
	return sealed, nil
}

// Hashes and signatures are bytea in the table, hex and base64 on the wire.
func insertCheckpoint(ctx context.Context, tx pgx.Tx, cp domain.Checkpoint) error {
	root, _ := hex.DecodeString(cp.MerkleRoot)
	head, _ := hex.DecodeString(cp.HeadHash)
	var keyID *string
	var sig []byte
	if cp.KeyID != "" {
		keyID = &cp.KeyID
		sig, _ = base64.StdEncoding.DecodeString(cp.Signature)
	}
	_, err := tx.Exec(ctx, `INSERT INTO lf.checkpoints (workspace_id, from_seq, to_seq, merkle_root, head_hash, key_id, signature, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, cp.WorkspaceID, cp.FromSeq, cp.ToSeq, root, head, keyID, sig, cp.CreatedAt)
	return err
}

func fillCheckpoint(cp *domain.Checkpoint, root, head, sig []byte) {
	cp.MerkleRoot, cp.HeadHash = hex.EncodeToString(root), hex.EncodeToString(head)
	cp.Signature = base64.StdEncoding.EncodeToString(sig)
	cp.CreatedAt = cp.CreatedAt.UTC()
}
