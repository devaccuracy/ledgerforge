// Package proof defines the LedgerForge audit formats: the event hash, the Merkle tree, the
// signed checkpoint and the receipt. It is pure and offline: no database, no network.
//
// Every hashed or signed message is a sequence of fields, each written as an 8-byte
// big-endian length followed by its bytes, so no two different inputs share an encoding.
// testdata/vectors.json lets implementations in other languages check themselves.
package proof

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
)

const (
	eventDomain      = "ledgerforge.event.v1"
	checkpointDomain = "ledgerforge.checkpoint.v1"
	// ReceiptVersion is the only receipt format this package produces and accepts.
	ReceiptVersion = "ledgerforge.receipt.v1"

	timeLayout = "2006-01-02T15:04:05.000000Z"
)

// Hash is a SHA-256 digest. On the wire it is lowercase hex.
type Hash [sha256.Size]byte

func (h Hash) String() string { return hex.EncodeToString(h[:]) }

// ParseHash accepts only the canonical form: 64 lowercase hex digits.
func ParseHash(s string) (Hash, error) {
	var h Hash
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != len(h) || hex.EncodeToString(b) != s {
		return h, fmt.Errorf("%q is not a hash of 64 lowercase hex digits", s)
	}
	copy(h[:], b)
	return h, nil
}

func appendField[T string | []byte](dst []byte, field T) []byte {
	dst = binary.BigEndian.AppendUint64(dst, uint64(len(field)))
	return append(dst, field...)
}

// FormatTime is the hashed form of a timestamp: UTC with exactly six fractional digits.
func FormatTime(t time.Time) string { return t.UTC().Format(timeLayout) }

// EventMessage is the encoding that EventHash hashes. payload must be the stored bytes.
func EventMessage(workspaceID string, seq int64, prev Hash, ev domain.Event, payload []byte) []byte {
	b := make([]byte, 0, 512+len(payload))
	b = appendField(b, eventDomain)
	b = appendField(b, workspaceID)
	b = appendField(b, strconv.FormatInt(seq, 10))
	b = appendField(b, prev[:])
	b = appendField(b, ev.ID)
	b = appendField(b, ev.Type)
	b = appendField(b, ev.SubjectType)
	b = appendField(b, ev.SubjectID)
	b = appendField(b, ev.ActorID)
	b = appendField(b, FormatTime(ev.OccurredAt))
	return appendField(b, payload)
}

// EventHash links an event to its predecessor. prev is all zero for seq 1. The sequence,
// hashes and Payload inside ev are ignored; the arguments are what count.
func EventHash(workspaceID string, seq int64, prev Hash, ev domain.Event, payload []byte) Hash {
	return sha256.Sum256(EventMessage(workspaceID, seq, prev, ev, payload))
}

func leafHash(event Hash) Hash {
	var b [1 + sha256.Size]byte
	copy(b[1:], event[:])
	return sha256.Sum256(b[:])
}

func nodeHash(left, right Hash) Hash {
	var b [1 + 2*sha256.Size]byte
	b[0] = 1
	copy(b[1:], left[:])
	copy(b[1+sha256.Size:], right[:])
	return sha256.Sum256(b[:])
}

func leafLevel(events []Hash) []Hash {
	level := make([]Hash, len(events))
	for i, h := range events {
		level[i] = leafHash(h)
	}
	return level
}

// raise replaces a level with its parents, in place. An odd last node moves up unchanged.
func raise(level []Hash) []Hash {
	n := 0
	for i := 0; i < len(level); i += 2 {
		if i+1 < len(level) {
			level[n] = nodeHash(level[i], level[i+1])
		} else {
			level[n] = level[i]
		}
		n++
	}
	return level[:n]
}

// MerkleRoot returns the root over event hashes in sequence order. No events give a zero hash.
func MerkleRoot(events []Hash) Hash {
	if len(events) == 0 {
		return Hash{}
	}
	level := leafLevel(events)
	for len(level) > 1 {
		level = raise(level)
	}
	return level[0]
}

// MerklePath returns the siblings from the leaf at index up to the root.
func MerklePath(events []Hash, index int) []domain.ProofStep {
	path := []domain.ProofStep{}
	for level := leafLevel(events); len(level) > 1; level = raise(level) {
		if index%2 == 1 {
			path = append(path, domain.ProofStep{Side: "left", Hash: level[index-1].String()})
		} else if index+1 < len(level) {
			path = append(path, domain.ProofStep{Side: "right", Hash: level[index+1].String()})
		}
		index /= 2
	}
	return path
}

// climb recomputes the root from one event and its path. The position and the tree size fix
// the side of every step and their number, so a path has exactly one valid shape.
func climb(event Hash, index, size int64, path []domain.ProofStep) (Hash, error) {
	h, used := leafHash(event), 0
	for ; size > 1; index, size = index/2, (size+1)/2 {
		side := "left"
		if index%2 == 0 {
			if index+1 == size {
				continue // odd node: moves up without a sibling
			}
			side = "right"
		}
		if used == len(path) {
			return h, errors.New("the proof is too short")
		}
		step := path[used]
		used++
		if step.Side != side {
			return h, fmt.Errorf("proof step %d is on side %q, want %q", used, step.Side, side)
		}
		sibling, err := ParseHash(step.Hash)
		if err != nil {
			return h, fmt.Errorf("proof step %d: %w", used, err)
		}
		if side == "left" {
			h = nodeHash(sibling, h)
		} else {
			h = nodeHash(h, sibling)
		}
	}
	if used != len(path) {
		return h, errors.New("the proof is too long")
	}
	return h, nil
}

// CheckpointMessage is the encoding that a checkpoint signature covers.
func CheckpointMessage(cp domain.Checkpoint) ([]byte, error) {
	root, err := ParseHash(cp.MerkleRoot)
	if err != nil {
		return nil, fmt.Errorf("merkle_root: %w", err)
	}
	head, err := ParseHash(cp.HeadHash)
	if err != nil {
		return nil, fmt.Errorf("head_hash: %w", err)
	}
	if !wholeMicros(cp.CreatedAt) {
		return nil, errors.New("created_at is more precise than a microsecond")
	}
	b := appendField(nil, checkpointDomain)
	b = appendField(b, cp.WorkspaceID)
	b = appendField(b, strconv.FormatInt(cp.FromSeq, 10))
	b = appendField(b, strconv.FormatInt(cp.ToSeq, 10))
	b = appendField(b, root[:])
	b = appendField(b, head[:])
	return appendField(b, FormatTime(cp.CreatedAt)), nil
}

// wholeMicros guards against digits that the hashed timestamp would silently drop.
func wholeMicros(t time.Time) bool { return t.Nanosecond()%1000 == 0 }

// KeyID names a public key: the first 8 bytes of its SHA-256, in hex.
func KeyID(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:8])
}

// Signer signs checkpoints with one Ed25519 key.
type Signer struct{ key ed25519.PrivateKey }

// NewSigner takes a 32-byte Ed25519 seed.
func NewSigner(seed []byte) (*Signer, error) {
	if len(seed) != ed25519.SeedSize {
		return nil, fmt.Errorf("an Ed25519 seed has %d bytes, got %d", ed25519.SeedSize, len(seed))
	}
	return &Signer{ed25519.NewKeyFromSeed(seed)}, nil
}

// ParseSigner takes the base64 form used by LF_SIGNING_KEY. Errors never quote the key.
func ParseSigner(s string) (*Signer, error) {
	seed, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, errors.New("the signing key is not valid base64")
	}
	return NewSigner(seed)
}

func (s *Signer) PublicKey() ed25519.PublicKey { return s.key.Public().(ed25519.PublicKey) }
func (s *Signer) KeyID() string                { return KeyID(s.PublicKey()) }

// Sign sets the checkpoint's KeyID and Signature.
func (s *Signer) Sign(cp *domain.Checkpoint) error {
	msg, err := CheckpointMessage(*cp)
	if err != nil {
		return err
	}
	cp.KeyID = s.KeyID()
	cp.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(s.key, msg))
	return nil
}

// EncodePublicKey and ParsePublicKey convert a public key to and from base64.
func EncodePublicKey(pub ed25519.PublicKey) string { return base64.StdEncoding.EncodeToString(pub) }

func ParsePublicKey(s string) (ed25519.PublicKey, error) {
	b, err := base64.StdEncoding.Strict().DecodeString(s)
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, errors.New("a public key is 32 bytes in base64")
	}
	return b, nil
}

var (
	// ErrUnsigned means the checkpoint carries no signature.
	ErrUnsigned = errors.New("the checkpoint is not signed")
	// ErrUntrustedKey means the checkpoint is signed, but by none of the trusted keys.
	ErrUntrustedKey = errors.New("the checkpoint is not signed by a trusted key")
	// ErrBadSignature means a trusted key is named but its signature does not match.
	ErrBadSignature = errors.New("the checkpoint signature is not valid")
)

// VerifyCheckpoint checks the signature of a checkpoint against the trusted keys.
func VerifyCheckpoint(cp domain.Checkpoint, trusted []ed25519.PublicKey) error {
	msg, err := CheckpointMessage(cp)
	if err != nil {
		return err
	}
	if cp.KeyID == "" && cp.Signature == "" {
		return ErrUnsigned
	}
	for _, pub := range trusted {
		if len(pub) != ed25519.PublicKeySize || KeyID(pub) != cp.KeyID {
			continue
		}
		sig, err := base64.StdEncoding.DecodeString(cp.Signature)
		if err != nil || base64.StdEncoding.EncodeToString(sig) != cp.Signature || !ed25519.Verify(pub, msg, sig) {
			return ErrBadSignature
		}
		return nil
	}
	return fmt.Errorf("%w (key_id %q)", ErrUntrustedKey, cp.KeyID)
}
