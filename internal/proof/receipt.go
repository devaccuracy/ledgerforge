package proof

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
)

// NewReceipt builds the receipt of the event at index within its checkpoint. events are the
// hashes of every event the checkpoint covers; payload is the stored payload of ev.
func NewReceipt(ev domain.Event, payload []byte, events []Hash, index int, cp domain.Checkpoint) domain.Receipt {
	ev.Payload = payload
	return domain.Receipt{
		Version: ReceiptVersion, Workspace: cp.WorkspaceID, Event: ev, EventPayload: string(payload),
		Proof: MerklePath(events, index), Checkpoint: cp,
	}
}

// ParseReceipt decodes one receipt and rejects unknown fields and trailing data, so nothing
// in the file can look verified without being checked.
func ParseReceipt(data []byte) (domain.Receipt, error) {
	var r domain.Receipt
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return r, fmt.Errorf("the receipt is not valid: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return r, errors.New("the receipt is followed by other data")
	}
	return r, nil
}

// VerifyReceipt proves offline that an event is covered by a checkpoint signed by one of the
// trusted keys. It returns nil only for that. ErrUnsigned and ErrUntrustedKey are returned
// after everything else has passed: the receipt is consistent, but nobody vouches for it.
func VerifyReceipt(r domain.Receipt, trusted []ed25519.PublicKey) error {
	ev, cp := r.Event, r.Checkpoint
	switch {
	case r.Version != ReceiptVersion:
		return fmt.Errorf("unsupported receipt version %q", r.Version)
	case r.Workspace == "" || r.Workspace != cp.WorkspaceID:
		return errors.New("the receipt and its checkpoint name different workspaces")
	case ev.Seq == nil:
		return errors.New("the event has no sequence number")
	case cp.FromSeq < 1 || *ev.Seq < cp.FromSeq || *ev.Seq > cp.ToSeq:
		return fmt.Errorf("event %d is outside the checkpoint's range %d to %d", *ev.Seq, cp.FromSeq, cp.ToSeq)
	case !wholeMicros(ev.OccurredAt):
		return errors.New("occurred_at is more precise than a microsecond")
	}
	if err := samePayload(ev.Payload, r.EventPayload); err != nil {
		return err
	}
	prev, err := ParseHash(ev.PrevHash)
	if err != nil {
		return fmt.Errorf("prev_hash: %w", err)
	}
	if *ev.Seq == 1 && prev != (Hash{}) {
		return errors.New("the first event must have a zero prev_hash")
	}
	hash := EventHash(r.Workspace, *ev.Seq, prev, ev, []byte(r.EventPayload))
	if hash.String() != ev.Hash {
		return fmt.Errorf("the event does not match its hash: computed %s, receipt says %s", hash, ev.Hash)
	}
	if *ev.Seq == cp.ToSeq && cp.HeadHash != ev.Hash {
		return errors.New("the checkpoint's head_hash is not the hash of its last event")
	}
	root, err := climb(hash, *ev.Seq-cp.FromSeq, cp.ToSeq-cp.FromSeq+1, r.Proof)
	if err != nil {
		return err
	}
	if root.String() != cp.MerkleRoot {
		return fmt.Errorf("the proof leads to root %s, the checkpoint says %s", root, cp.MerkleRoot)
	}
	return VerifyCheckpoint(cp, trusted)
}

// samePayload requires the readable event.payload to say the same as the hashed bytes. Both
// are reduced to the form json.Marshal gives a RawMessage, which hides only insignificant
// whitespace and the escaping of <, >, & and U+2028/9.
func samePayload(shown json.RawMessage, hashed string) error {
	a, errA := json.Marshal(shown)
	b, errB := json.Marshal(json.RawMessage(hashed))
	if errA != nil || errB != nil || len(shown) == 0 || hashed == "" {
		return errors.New("the event payload is not valid JSON")
	}
	if !bytes.Equal(a, b) {
		return errors.New("event.payload differs from event_payload, which is what was hashed")
	}
	return nil
}
