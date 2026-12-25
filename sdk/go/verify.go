package ledgerforge

import (
	"bytes"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ErrWebhookSignature means that a delivery cannot be trusted.
var ErrWebhookSignature = errors.New("ledgerforge: the webhook signature is not valid")

// WebhookTolerance is the largest accepted difference between a signature's time and now.
const WebhookTolerance = 5 * time.Minute

// VerifyWebhook checks the LedgerForge-Signature header and returns the event. body must be the
// bytes exactly as received.
func VerifyWebhook(body []byte, signature, secret string) (WebhookEvent, error) {
	return verifyWebhook(body, signature, secret, time.Now())
}

func verifyWebhook(body []byte, signature, secret string, now time.Time) (WebhookEvent, error) {
	var ev WebhookEvent
	if secret == "" {
		return ev, errors.New("ledgerforge: a webhook secret is required")
	}
	var stamp string
	var macs [][]byte
	for part := range strings.SplitSeq(signature, ",") {
		name, value, _ := strings.Cut(strings.TrimSpace(part), "=")
		switch name {
		case "t":
			if stamp != "" {
				return ev, ErrWebhookSignature
			}
			stamp = value
		case "v1":
			if mac, err := parseHash(value); err == nil {
				macs = append(macs, mac)
			}
		}
	}
	if !digits(stamp) || len(stamp) > 12 {
		return ev, ErrWebhookSignature
	}
	h := hmac.New(sha256.New, []byte(secret))
	h.Write([]byte(stamp + "."))
	h.Write(body)
	want, ok := h.Sum(nil), false
	for _, mac := range macs {
		ok = hmac.Equal(mac, want) || ok // constant time
	}
	seconds, err := strconv.ParseInt(stamp, 10, 64)
	if err != nil || !ok || now.Sub(time.Unix(seconds, 0)).Abs() > WebhookTolerance {
		return ev, ErrWebhookSignature
	}
	if err := json.Unmarshal(body, &ev); err != nil {
		return ev, fmt.Errorf("ledgerforge: decode webhook: %w", err)
	}
	return ev, nil
}

func parseHash(s string) ([]byte, error) {
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != sha256.Size || hex.EncodeToString(b) != s {
		return nil, fmt.Errorf("%q is not a hash of 64 lowercase hex digits", s)
	}
	return b, nil
}

// encode writes each field as an 8-byte big-endian length and its bytes.
func encode(fields ...string) []byte {
	var b []byte
	for _, f := range fields {
		b = binary.BigEndian.AppendUint64(b, uint64(len(f)))
		b = append(b, f...)
	}
	return b
}

func hashedTime(t time.Time) (string, error) {
	if t.Nanosecond()%1000 != 0 {
		return "", errors.New("a time is more precise than a microsecond")
	}
	return t.UTC().Format("2006-01-02T15:04:05.000000Z"), nil
}

// ParseReceipt reads one receipt, for example from a file somebody sent, for VerifyReceipt.
func ParseReceipt(data []byte) (Receipt, error) {
	var r *Receipt
	if err := json.Unmarshal(data, &r); err != nil {
		return Receipt{}, fmt.Errorf("ledgerforge: decode receipt: %w", err)
	}
	if r == nil {
		return Receipt{}, errors.New("ledgerforge: decode receipt: it is null")
	}
	return *r, nil
}

func (r *Receipt) UnmarshalJSON(data []byte) error {
	type plain Receipt
	fields, err := members(data, plain{})
	if err != nil {
		return err
	}
	if _, err := members(fields["event"], Event{}); err != nil {
		return fmt.Errorf("event: %w", err)
	}
	if _, err := members(fields["checkpoint"], Checkpoint{}); err != nil {
		return fmt.Errorf("checkpoint: %w", err)
	}
	var steps []json.RawMessage
	if err := json.Unmarshal(fields["proof"], &steps); err != nil {
		return fmt.Errorf("proof: %w", err)
	}
	for _, step := range steps {
		if _, err := members(step, ProofStep{}); err != nil {
			return fmt.Errorf("proof: %w", err)
		}
	}
	return json.Unmarshal(data, (*plain)(r))
}

// members splits an object whose names must be those of the struct like, exactly and once.
func members(data []byte, like any) (map[string]json.RawMessage, error) {
	d := json.NewDecoder(bytes.NewReader(data))
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return nil, errors.New("an object is missing")
	}
	var names []string
	for typ, i := reflect.TypeOf(like), 0; i < typ.NumField(); i++ {
		name, _, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
		names = append(names, name)
	}
	out := map[string]json.RawMessage{}
	for d.More() {
		t, err := d.Token()
		if err != nil {
			return nil, err
		}
		name, _ := t.(string)
		if _, repeated := out[name]; repeated || !slices.Contains(names, name) {
			return nil, fmt.Errorf("the field %q is unknown or repeated", name)
		}
		var value json.RawMessage
		if err := d.Decode(&value); err != nil {
			return nil, err
		}
		out[name] = value
	}
	return out, nil
}

// VerifyReceipt proves offline that the event happened as the receipt says, under a checkpoint
// signed by a trusted key. It returns nil only for that. Trusted keys are base64 Ed25519 public
// keys, from the audit status. Get them once, over a channel you trust, and never from the
// receipt's sender. Read the receipt with ParseReceipt.
func VerifyReceipt(r Receipt, trustedKeys []string) error {
	if err := verifyReceipt(r); err != nil {
		return fmt.Errorf("ledgerforge: receipt: %w", err)
	}
	return VerifyCheckpoint(r.Checkpoint, trustedKeys)
}

func verifyReceipt(r Receipt) error {
	ev, cp := r.Event, r.Checkpoint
	switch {
	case r.Version != "ledgerforge.receipt.v1":
		return fmt.Errorf("unsupported version %q", r.Version)
	case r.WorkspaceID == "" || r.WorkspaceID != cp.WorkspaceID:
		return errors.New("it and its checkpoint name different workspaces")
	case ev.Seq == nil || cp.FromSeq < 1 || *ev.Seq < cp.FromSeq || *ev.Seq > cp.ToSeq:
		return errors.New("the event is outside the checkpoint's range")
	}
	// The readable payload must say what the hashed text says. Marshalling both removes only
	// whitespace and differences in HTML escaping.
	shown, errShown := json.Marshal(ev.Payload)
	hashed, errHashed := json.Marshal(json.RawMessage(r.EventPayload))
	if errShown != nil || errHashed != nil || len(ev.Payload) == 0 || r.EventPayload == "" || !bytes.Equal(shown, hashed) {
		return errors.New("event.payload differs from event_payload, which is what was hashed")
	}
	prev, err := parseHash(ev.PrevHash)
	if err != nil {
		return err
	}
	if *ev.Seq == 1 && !bytes.Equal(prev, make([]byte, sha256.Size)) {
		return errors.New("the first event must have a zero prev_hash")
	}
	at, err := hashedTime(ev.OccurredAt)
	if err != nil {
		return err
	}
	h := sha256.Sum256(encode("ledgerforge.event.v1", r.WorkspaceID, strconv.FormatInt(*ev.Seq, 10), string(prev),
		ev.ID, ev.Type, ev.SubjectType, ev.SubjectID, ev.ActorID, at, r.EventPayload))
	if hex.EncodeToString(h[:]) != ev.Hash {
		return errors.New("the event does not match its hash")
	}
	if *ev.Seq == cp.ToSeq && cp.HeadHash != ev.Hash {
		return errors.New("head_hash is not the hash of the last event")
	}
	root, err := climb(h, *ev.Seq-cp.FromSeq, cp.ToSeq-cp.FromSeq+1, r.Proof)
	if err != nil {
		return err
	}
	if hex.EncodeToString(root[:]) != cp.MerkleRoot {
		return errors.New("the proof does not lead to the checkpoint's root")
	}
	return nil
}

// climb recomputes the Merkle root. Position and size fix the side and number of steps, so a
// path has one valid shape.
func climb(event [32]byte, index, size int64, path []ProofStep) ([32]byte, error) {
	shape := errors.New("the proof has the wrong shape")
	h := sha256.Sum256(append([]byte{0}, event[:]...))
	for ; size > 1; index, size = index/2, (size+1)/2 {
		side := "left"
		if index%2 == 0 {
			if index+1 == size {
				continue // an odd last node moves up unchanged
			}
			side = "right"
		}
		if len(path) == 0 || path[0].Side != side {
			return h, shape
		}
		sibling, err := parseHash(path[0].Hash)
		if err != nil {
			return h, err
		}
		path = path[1:]
		if side == "left" {
			h = sha256.Sum256(append(append([]byte{1}, sibling...), h[:]...))
		} else {
			h = sha256.Sum256(append(append([]byte{1}, h[:]...), sibling...))
		}
	}
	if len(path) != 0 {
		return h, shape
	}
	return h, nil
}

// ErrUntrusted means that a checkpoint is unsigned, or signed by none of the trusted keys.
var ErrUntrusted = errors.New("ledgerforge: the checkpoint is not signed by a trusted key")

// VerifyCheckpoint checks a checkpoint's signature against keys you trust.
func VerifyCheckpoint(cp Checkpoint, trustedKeys []string) error {
	root, err := parseHash(cp.MerkleRoot)
	if err != nil {
		return fmt.Errorf("ledgerforge: merkle_root: %w", err)
	}
	head, err := parseHash(cp.HeadHash)
	if err != nil {
		return fmt.Errorf("ledgerforge: head_hash: %w", err)
	}
	at, err := hashedTime(cp.CreatedAt)
	if err != nil {
		return fmt.Errorf("ledgerforge: created_at: %w", err)
	}
	message := encode("ledgerforge.checkpoint.v1", cp.WorkspaceID, strconv.FormatInt(cp.FromSeq, 10), strconv.FormatInt(cp.ToSeq, 10),
		string(root), string(head), at)
	for _, text := range trustedKeys {
		key, err := base64.StdEncoding.Strict().DecodeString(text)
		if err != nil || len(key) != ed25519.PublicKeySize {
			return errors.New("ledgerforge: a public key is 32 bytes in base64")
		}
		if id := sha256.Sum256(key); hex.EncodeToString(id[:8]) != cp.KeyID {
			continue
		}
		signature, err := base64.StdEncoding.Strict().DecodeString(cp.Signature)
		if err != nil || !ed25519.Verify(key, message, signature) {
			return errors.New("ledgerforge: the checkpoint signature is not valid")
		}
		return nil
	}
	return ErrUntrusted
}
