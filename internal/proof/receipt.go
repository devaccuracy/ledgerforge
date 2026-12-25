package proof

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"time"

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

// ParseReceipt decodes one receipt. encoding/json matches names case-insensitively and lets
// the last duplicate win, so a file could show one event and verify another. Every name must
// therefore be known, exact and unique, except inside the event payload, which is compared
// with the hashed bytes instead.
func ParseReceipt(data []byte) (domain.Receipt, error) {
	var r domain.Receipt
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := checkNames(dec, reflect.TypeOf(r), ""); err != nil {
		return r, fmt.Errorf("the receipt is not valid: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return r, errors.New("the receipt is followed by other data")
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return domain.Receipt{}, fmt.Errorf("the receipt is not valid: %w", err)
	}
	return r, nil
}

// checkNames reads one value and compares the names in it with the JSON tags of t.
func checkNames(dec *json.Decoder, t reflect.Type, path string) error {
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	isStruct := t.Kind() == reflect.Struct && t != reflect.TypeFor[time.Time]()
	if !isStruct && (t.Kind() != reflect.Slice || t == reflect.TypeFor[json.RawMessage]()) {
		var skip json.RawMessage
		return dec.Decode(&skip)
	}
	want := json.Delim('[')
	if isStruct {
		want = '{'
	}
	open, err := dec.Token()
	if err != nil {
		return err
	}
	if open != want {
		return fmt.Errorf("%q must start with %s", path, want)
	}
	seen := map[string]bool{}
	for dec.More() {
		if !isStruct {
			if err := checkNames(dec, t.Elem(), path); err != nil {
				return err
			}
			continue
		}
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		name, _ := tok.(string)
		if seen[name] {
			return fmt.Errorf("the field %q appears more than once", path+name)
		}
		seen[name] = true
		var field reflect.Type
		for i := range t.NumField() {
			if tag, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ","); tag == name {
				field = t.Field(i).Type
			}
		}
		if field == nil {
			return fmt.Errorf("the field %q is unknown", path+name)
		}
		if err := checkNames(dec, field, path+name+"."); err != nil {
			return err
		}
	}
	_, err = dec.Token()
	return err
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
