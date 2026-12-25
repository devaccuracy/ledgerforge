package store

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
)

// ID prefixes. Every prefix is three letters, so the random part starts at index 4.
const (
	PrefixWorkspace = "wsp"
	PrefixLedger    = "led"
	PrefixAccount   = "acc"
	PrefixTransfer  = "trf"
	PrefixPrincipal = "prn"
	PrefixKey       = "key"
	PrefixAdmission = "adm"
	PrefixApproval  = "apr"
	PrefixEvent     = "evt"
	PrefixWebhook   = "whk"
)

var idEncoding = base32.NewEncoding("0123456789abcdefghjkmnpqrstvwxyz").WithPadding(base32.NoPadding)

var idState struct {
	sync.Mutex
	last [16]byte
}

// NewID returns prefix_ followed by 26 characters: a 48-bit millisecond timestamp and
// 80 random bits. IDs from one process sort strictly in creation order.
func NewID(prefix string) string {
	idState.Lock()
	defer idState.Unlock()
	var b [16]byte
	var ms [8]byte
	binary.BigEndian.PutUint64(ms[:], uint64(time.Now().UnixMilli()))
	copy(b[:6], ms[2:])
	if string(b[:6]) <= string(idState.last[:6]) {
		b = idState.last
		for i := 15; i >= 0; i-- {
			b[i]++
			if b[i] != 0 {
				break
			}
		}
	} else if _, err := rand.Read(b[6:]); err != nil {
		panic(err)
	}
	idState.last = b
	return prefix + "_" + idEncoding.EncodeToString(b[:])
}

// Event types. Payloads are the resulting resource unless noted.
const (
	EventAssetCreated      = "asset.created"
	EventLedgerCreated     = "ledger.created"
	EventAccountCreated    = "account.created"
	EventAccountUpdated    = "account.updated"
	EventTransferScheduled = "transfer.scheduled"
	EventTransferAwaiting  = "transfer.awaiting_approval"
	EventTransferHeld      = "transfer.held"
	EventTransferCaptured  = "transfer.captured" // partial capture; the hold stays open
	EventTransferPosted    = "transfer.posted"
	EventTransferReleased  = "transfer.released"
	EventTransferRejected  = "transfer.rejected"
	EventTransferExpired   = "transfer.expired"
	EventTransferFailed    = "transfer.failed"
	EventApprovalRequested = "approval.requested"
	EventApprovalApproved  = "approval.approved"
	EventApprovalRejected  = "approval.rejected"
	EventApprovalExpired   = "approval.expired"
	EventApprovalCanceled  = "approval.canceled"
	EventPolicyUpdated     = "policy.updated"
	EventPolicyDeleted     = "policy.deleted"
	EventPolicyDenied      = "policy.denied"
	EventAgentCreated      = "agent.created"
	EventAgentUpdated      = "agent.updated"
	EventAgentFrozen       = "agent.frozen"
	EventAgentUnfrozen     = "agent.unfrozen"
	EventAgentRevoked      = "agent.revoked"
	EventKeyCreated        = "key.created"
	EventKeyRevoked        = "key.revoked"
	EventWorkspaceCreated  = "workspace.created"
	EventWorkspaceHalted   = "workspace.halted"
	EventWorkspaceResumed  = "workspace.resumed"
	EventWebhookCreated    = "webhook.created"
	EventWebhookUpdated    = "webhook.updated"
	EventSigningStarted    = "audit.signing_started" // payload: key_id, unsigned_to_seq
	EventAuditResumed      = "audit.resumed"         // payload: domain.SealingResume
)

// Append journals an event in the caller's transaction, so an event exists exactly when the
// change it describes commits. The audit sealer hashes the stored payload bytes later.
// Payloads must never contain secrets.
func Append(ctx context.Context, tx pgx.Tx, workspaceID, eventType, subjectID, actorID string, payload any) (domain.Event, error) {
	return AppendAt(ctx, tx, workspaceID, eventType, subjectID, actorID, payload, Now())
}

// AppendAt is Append for an event whose time must equal a time stored with the change.
func AppendAt(ctx context.Context, tx pgx.Tx, workspaceID, eventType, subjectID, actorID string, payload any, at time.Time) (domain.Event, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return domain.Event{}, fmt.Errorf("encode %s event: %w", eventType, err)
	}
	subjectType, _, _ := strings.Cut(eventType, ".")
	ev := domain.Event{
		ID: NewID(PrefixEvent), Type: eventType, SubjectType: subjectType, SubjectID: subjectID,
		ActorID: actorID, Payload: body, OccurredAt: at,
	}
	_, err = tx.Exec(ctx, `INSERT INTO lf.events (id, workspace_id, type, subject_type, subject_id, actor_id, payload, occurred_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7::text::json, $8)`,
		ev.ID, workspaceID, ev.Type, ev.SubjectType, ev.SubjectID, ev.ActorID, string(body), ev.OccurredAt)
	if err != nil {
		return domain.Event{}, fmt.Errorf("journal %s: %w", eventType, err)
	}
	return ev, nil
}

// Now is the current UTC time at PostgreSQL's microsecond precision, so a value read back
// equals the value written.
func Now() time.Time { return time.Now().UTC().Truncate(time.Microsecond) }
