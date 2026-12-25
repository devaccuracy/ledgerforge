package audit

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"sync"
	"time"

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
// checkpoint, and returns how many it sealed. Workspaces take turns, and the list is read again
// before every round, so a large backlog in one delays no other, not even one whose events
// arrive during the call. A failure in one workspace does not stop the others.
func (s *Service) Seal(ctx context.Context, batch int) (int, error) {
	if batch <= 0 {
		batch = defaultBatch
	}
	batch = min(batch, maxBatch)
	if err := s.start(ctx); err != nil {
		return 0, err
	}
	unsigned, err := s.awaitingSignature(ctx)
	if err != nil {
		return 0, err
	}
	total := 0
	failed := map[string]bool{}
	var failures []error
	for more := true; more; {
		more = false
		queue, err := s.unsealed(ctx)
		if err != nil {
			return total, errors.Join(append(failures, err)...)
		}
		// A few at a time: switching signing on concerns every workspace at once, and new events
		// must not wait for all of them.
		n := min(len(unsigned), unsignedPerRound)
		queue, unsigned = append(queue, unsigned[:n]...), unsigned[n:]
		more = len(unsigned) > 0
		for _, ws := range queue {
			if failed[ws] {
				continue
			}
			if err := ctx.Err(); err != nil {
				return total, errors.Join(append(failures, err)...)
			}
			n, err := s.sealBatch(ctx, ws, batch)
			total += n
			if err != nil {
				failed[ws] = true
				failures = append(failures, fmt.Errorf("seal workspace %s: %w", ws, err))
			}
			more = more || n == batch
		}
	}
	return total, errors.Join(failures...)
}

// start runs once in each process that seals. It learns every chain head, so a change is noticed
// even in a workspace that is quiet at the time. It never ends a stop.
func (s *Service) start(ctx context.Context) error {
	s.memory.Lock()
	defer s.memory.Unlock()
	if s.memory.started {
		return nil
	}
	rows, err := s.db.Pool.Query(ctx, `SELECT h.workspace_id, h.seq, h.hash,
			ARRAY(SELECT e.id FROM lf.events e WHERE e.workspace_id = h.workspace_id AND e.subject_type = 'audit' AND e.subject_id = h.workspace_id AND e.type = $1 ORDER BY e.pos)
		FROM lf.chain_heads h`, store.EventAuditResumed)
	if err != nil {
		return fmt.Errorf("load the chain heads: %w", err)
	}
	heads := map[string]chainHead{}
	var ws string
	var seq int64
	var hash []byte
	var resumes []string
	if _, err := pgx.ForEachRow(rows, []any{&ws, &seq, &hash, &resumes}, func() error {
		h := chainHead{seq: seq, resumes: slices.Clone(resumes)}
		copy(h.hash[:], hash)
		heads[ws] = h
		return nil
	}); err != nil {
		return fmt.Errorf("load the chain heads: %w", err)
	}
	s.memory.heads, s.memory.reported, s.memory.unsigned, s.memory.started = heads, map[string]bool{}, map[string]bool{}, true
	return nil
}

// refreshUnsigned is how often the workspaces without a signature are looked up again.
const refreshUnsigned = time.Minute

const unsignedPerRound = 50

// awaitingSignature returns the workspaces whose newest checkpoint is unsigned although this
// server has a key. They stay on the list, even if nothing happens in them, until it is signed.
func (s *Service) awaitingSignature(ctx context.Context) ([]string, error) {
	if s.signer == nil {
		return nil, nil
	}
	s.memory.Lock()
	defer s.memory.Unlock()
	if now := time.Now(); now.Sub(s.memory.refreshed) >= refreshUnsigned {
		rows, err := s.db.Pool.Query(ctx, `SELECT h.workspace_id FROM lf.chain_heads h
			JOIN lf.checkpoints c ON c.workspace_id = h.workspace_id AND c.to_seq = h.seq WHERE c.signature IS NULL`)
		if err != nil {
			return nil, fmt.Errorf("find unsigned chains: %w", err)
		}
		list, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return nil, fmt.Errorf("find unsigned chains: %w", err)
		}
		clear(s.memory.unsigned)
		for _, ws := range list {
			s.memory.unsigned[ws] = true
		}
		s.memory.refreshed = now
	}
	return slices.Sorted(maps.Keys(s.memory.unsigned)), nil
}

// unsealed lists the workspaces with unsealed events. It jumps from one to the next in the
// partial index instead of reading the backlog.
func (s *Service) unsealed(ctx context.Context) ([]string, error) {
	rows, err := s.db.Pool.Query(ctx, `WITH RECURSIVE w AS (
			(SELECT workspace_id FROM lf.events WHERE seq IS NULL ORDER BY workspace_id LIMIT 1)
			UNION ALL
			SELECT (SELECT e.workspace_id FROM lf.events e WHERE e.seq IS NULL AND e.workspace_id > w.workspace_id
			        ORDER BY e.workspace_id LIMIT 1) FROM w WHERE w.workspace_id IS NOT NULL)
		SELECT workspace_id FROM w WHERE workspace_id IS NOT NULL`)
	if err != nil {
		return nil, fmt.Errorf("find unsealed events: %w", err)
	}
	queue, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("find unsealed events: %w", err)
	}
	return queue, nil
}

type chainHead struct {
	seq  int64
	hash proof.Hash
	// resumes are the audit.resumed events known with this head, in the order of writing. Another
	// newest one means that an operator accepted a chain since. IDs tell which are known,
	// because positions can repeat after a restore, and clocks can be wrong.
	resumes []string
	payload string // of the newest resume, only in a head read from the database
}

func (h chainHead) lastResume() string {
	if len(h.resumes) == 0 {
		return ""
	}
	return h.resumes[len(h.resumes)-1]
}

// newResume tells whether stored has a newest resume that h does not know.
func (h chainHead) newResume(stored chainHead) bool {
	last := stored.lastResume()
	return last != "" && !slices.Contains(h.resumes, last)
}

// memory holds the newest chain head this process saw in each workspace. A database whose chain
// went backwards or changed below that point was rewritten or restored, and sealing on top
// would sign the result. This protects a running process only: a restart forgets it, and unless
// a stop was recorded before, nothing but a checkpoint kept outside the database can tell.
type memory struct {
	sync.Mutex
	started   bool
	heads     map[string]chainHead
	reported  map[string]bool
	unsigned  map[string]bool // see awaitingSignature
	refreshed time.Time
}

func (m *memory) get(ws string) chainHead {
	m.Lock()
	defer m.Unlock()
	return m.heads[ws]
}

// advance never moves back, because two calls can finish out of order, unless an operator
// accepted another chain; then resumed is true. signed says whether the newest checkpoint has a
// signature.
func (m *memory) advance(ws string, h chainHead, signed bool) (resumed bool) {
	m.Lock()
	defer m.Unlock()
	known := m.heads[ws]
	resumed = known.newResume(h)
	if resumed || h.lastResume() == known.lastResume() && h.seq > known.seq {
		// Keep the resumes that a restore removed, so that they never count as new again.
		all := slices.DeleteFunc(slices.Clone(known.resumes), func(id string) bool { return slices.Contains(h.resumes, id) })
		h.resumes, h.payload = append(all, h.resumes...), ""
		m.heads[ws] = h
	}
	if signed {
		delete(m.unsigned, ws)
	}
	delete(m.reported, ws)
	return resumed
}

// firstReport is true once for each interruption, so the log is not flooded.
func (m *memory) firstReport(ws string) bool {
	m.Lock()
	defer m.Unlock()
	if m.reported[ws] {
		return false
	}
	m.reported[ws] = true
	return true
}

const resumeAdvice = "; sealing has stopped. Compare with an exported anchor, and run `ledgerforge audit resume` only if the change was intended, such as a restored backup"

// acceptedHead reads the chain head that an operator accepted.
func acceptedHead(payload string) (chainHead, bool) {
	var p domain.SealingResume
	if err := json.Unmarshal([]byte(payload), &p); err != nil {
		return chainHead{}, false
	}
	hash, err := proof.ParseHash(p.CurrentHash)
	return chainHead{seq: p.CurrentSeq, hash: hash}, err == nil && p.CurrentSeq >= 0 && (p.CurrentSeq == 0) == (hash == proof.Hash{})
}

// checkHead compares the stored chain with a head seen earlier and returns what is wrong, or "".
// After a new resume, the head that the operator accepted takes the place of the earlier one.
// expected is the head it compared with.
func checkHead(ctx context.Context, tx pgx.Tx, ws string, known, stored chainHead) (problem string, expected chainHead, err error) {
	if known.newResume(stored) {
		accepted, ok := acceptedHead(stored.payload)
		if !ok {
			return fmt.Sprintf("the event %s says that sealing was resumed, but its payload cannot be read%s", stored.lastResume(), resumeAdvice), known, nil
		}
		known = accepted
	}
	problem, err = compareHead(ctx, tx, ws, known, stored)
	return problem, known, err
}

func compareHead(ctx context.Context, tx pgx.Tx, ws string, known, stored chainHead) (string, error) {
	if known.seq == 0 {
		return "", nil
	}
	if stored.seq < known.seq {
		return fmt.Sprintf("the chain went back from event %d to %d%s", known.seq, stored.seq, resumeAdvice), nil
	}
	hash := stored.hash[:]
	if stored.seq > known.seq { // another process sealed more; it must have built on what we know
		err := tx.QueryRow(ctx, `SELECT hash FROM lf.events WHERE workspace_id = $1 AND seq = $2`, ws, known.seq).Scan(&hash)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return "", err
		}
		if err != nil {
			hash = nil
		}
	}
	if !bytes.Equal(hash, known.hash[:]) {
		return fmt.Sprintf("the hash of sealed event %d has changed%s", known.seq, resumeAdvice), nil
	}
	return "", nil
}

// readStop returns why some sealer refuses to seal the workspace, or "".
func readStop(ctx context.Context, tx pgx.Tx, ws string) (problem string, err error) {
	err = tx.QueryRow(ctx, `SELECT problem FROM lf.sealing_stops WHERE workspace_id = $1`, ws).Scan(&problem)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return problem, err
}

func readHead(ctx context.Context, tx pgx.Tx, ws string) (chainHead, error) {
	var h chainHead
	var hash []byte
	err := tx.QueryRow(ctx, `SELECT coalesce(array_agg(id ORDER BY pos), '{}'), coalesce((array_agg(payload::text ORDER BY pos DESC))[1], '') FROM lf.events
		WHERE workspace_id = $1 AND subject_type = 'audit' AND subject_id = $1 AND type = $2`, ws, store.EventAuditResumed).Scan(&h.resumes, &h.payload)
	if err != nil {
		return h, err
	}
	err = tx.QueryRow(ctx, `SELECT seq, hash FROM lf.chain_heads WHERE workspace_id = $1`, ws).Scan(&h.seq, &hash)
	if errors.Is(err, pgx.ErrNoRows) {
		return h, nil
	}
	if err == nil && copy(h.hash[:], hash) != len(h.hash) {
		err = errors.New("the chain head is damaged")
	}
	return h, err
}

// headSigned tells whether the checkpoint that ends at the head has a signature. Without a
// checkpoint, exists is false.
func headSigned(ctx context.Context, tx pgx.Tx, ws string, head chainHead) (signed, exists bool, err error) {
	err = tx.QueryRow(ctx, `SELECT signature IS NOT NULL FROM lf.checkpoints WHERE workspace_id = $1 AND to_seq = $2`, ws, head.seq).Scan(&signed)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, false, nil
	}
	return signed, err == nil, err
}

func lockSealing(ctx context.Context, tx pgx.Tx, ws, function string) pgx.Row {
	return tx.QueryRow(ctx, `SELECT `+function+`(hashtextextended('lf_seal:' || $1, 0))::text`, ws)
}

// ResumeSealing accepts the present chain and ends a stop, if there is one. The event records
// what was accepted, and running sealers then compare with that instead of what they remember.
func (s *Service) ResumeSealing(ctx context.Context, a domain.Actor) (domain.SealingResume, error) {
	var out domain.SealingResume
	if !a.Operator {
		return out, domain.Forbidden("only an operator can resume sealing")
	}
	err := s.db.InSystem(ctx, func(tx pgx.Tx) error {
		var done string
		if err := lockSealing(ctx, tx, a.WorkspaceID, "pg_advisory_xact_lock").Scan(&done); err != nil {
			return err
		}
		out = domain.SealingResume{}
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM lf.workspaces WHERE id = $1)`, a.WorkspaceID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return domain.NotFound("workspace", a.WorkspaceID)
		}
		var hash []byte
		var at time.Time
		err := tx.QueryRow(ctx, `DELETE FROM lf.sealing_stops WHERE workspace_id = $1 RETURNING problem, stopped_at, remembered_seq, remembered_hash`, a.WorkspaceID).
			Scan(&out.Problem, &at, &out.RememberedSeq, &hash)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil {
			at = at.UTC()
			out.StoppedAt, out.RememberedHash = &at, hex.EncodeToString(hash)
		}
		head, err := readHead(ctx, tx, a.WorkspaceID)
		if err != nil {
			return err
		}
		out.CurrentSeq, out.CurrentHash = head.seq, head.hash.String()
		ev, err := store.Append(ctx, tx, a.WorkspaceID, store.EventAuditResumed, a.WorkspaceID, a.ID(), out)
		if err != nil {
			return err
		}
		if head, err = readHead(ctx, tx, a.WorkspaceID); err == nil && head.lastResume() != ev.ID {
			return domain.E(http.StatusConflict, domain.CodeInvalidState,
				"the event %s has a later position than any new event, so sealers would ignore this resume; check lf.events and its pos sequence", head.lastResume())
		}
		return err
	})
	if err != nil {
		return domain.SealingResume{}, wrap(err)
	}
	return out, nil
}

// sealBatch seals the oldest unsealed events of one workspace. "Unsealed" is a property of the
// row and not a position, so an event that commits late with a lower position is simply picked
// up by a later batch.
func (s *Service) sealBatch(ctx context.Context, ws string, batch int) (sealed int, err error) {
	var head chainHead
	var stopped string
	var locked, signed, needsKey bool
	err = s.db.InSystem(ctx, func(tx pgx.Tx) (err error) {
		sealed, stopped, head, locked, signed, needsKey = 0, "", chainHead{}, false, false, false
		// The lock is taken in its own statement: under READ COMMITTED the next statement then
		// sees everything the previous holder committed.
		var got string
		if err := lockSealing(ctx, tx, ws, "pg_try_advisory_xact_lock").Scan(&got); err != nil {
			return err
		}
		if locked = got == "true"; !locked {
			return nil // another process is sealing this workspace
		}
		head, err = readHead(ctx, tx, ws)
		if err != nil {
			return err
		}
		var expected chainHead
		if stopped, expected, err = checkHead(ctx, tx, ws, s.memory.get(ws), head); err != nil {
			return err
		}
		if stopped != "" {
			_, err := tx.Exec(ctx, `INSERT INTO lf.sealing_stops (workspace_id, problem, remembered_seq, remembered_hash) VALUES ($1, $2, $3, $4)
				ON CONFLICT DO NOTHING`, ws, stopped, expected.seq, expected.hash[:])
			return err
		}
		if stopped, err = readStop(ctx, tx, ws); err != nil || stopped != "" {
			return err
		}
		var exists bool
		if signed, exists, err = headSigned(ctx, tx, ws, head); err != nil {
			return err
		}
		if s.signer == nil && signed {
			needsKey = true // an unsigned checkpoint here would look like a removed signature
			return nil
		}
		if s.signer != nil && exists && !signed {
			// The next checkpoint, made in this transaction, is signed.
			if _, err := store.Append(ctx, tx, ws, store.EventSigningStarted, ws, "system", map[string]any{"key_id": s.signer.KeyID(), "unsigned_to_seq": head.seq}); err != nil {
				return err
			}
		}
		seq, prev := head.seq, head.hash
		rows, err := tx.Query(ctx, `SELECT `+eventColumns+` FROM lf.events
			WHERE workspace_id = $1 AND seq IS NULL ORDER BY pos LIMIT $2`, ws, batch)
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
		sealed, signed = len(ids), s.signer != nil
		head.seq, head.hash = seq, prev
		return nil
	})
	if err != nil {
		return 0, err
	}
	if stopped != "" {
		// Not an error of the call: that would slow down sealing for every other workspace.
		if s.memory.firstReport(ws) {
			slog.Error("audit chain changed", "workspace", ws, "problem", stopped)
		}
		return 0, nil
	}
	if locked && s.memory.advance(ws, head, signed) {
		slog.Warn("audit resume accepted; the chain remembered before is forgotten", "workspace", ws, "event", head.lastResume(), "accepted", head.payload)
	}
	if needsKey {
		if s.memory.firstReport(ws + " key") {
			slog.Error("this server has no LF_SIGNING_KEY and cannot seal a workspace whose checkpoints are signed; every server that seals needs the key", "workspace", ws)
		}
		return 0, nil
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
