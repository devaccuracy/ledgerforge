package proof

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
)

var update = flag.Bool("update", false, "rewrite testdata/vectors.json")

type vectors struct {
	Comment string        `json:"comment"`
	Events  []eventVector `json:"events"`
	Merkle  []merkleTree  `json:"merkle"`
	Signing struct {
		Seed       string            `json:"seed_hex"`
		PublicKey  string            `json:"public_key_base64"`
		KeyID      string            `json:"key_id"`
		Checkpoint domain.Checkpoint `json:"checkpoint"`
		Message    string            `json:"message_hex"`
	} `json:"signing"`
	Receipt domain.Receipt `json:"receipt"`
}

type eventVector struct {
	WorkspaceID string `json:"workspace_id"`
	Seq         int64  `json:"seq"`
	PrevHash    string `json:"prev_hash"`
	ID          string `json:"id"`
	Type        string `json:"type"`
	SubjectType string `json:"subject_type"`
	SubjectID   string `json:"subject_id"`
	ActorID     string `json:"actor_id"`
	OccurredAt  string `json:"occurred_at"`
	Payload     string `json:"payload"`
	Message     string `json:"message_hex"`
	Hash        string `json:"hash"`
}

type merkleTree struct {
	EventHashes []string             `json:"event_hashes"`
	Root        string               `json:"root"`
	Paths       [][]domain.ProofStep `json:"paths"`
}

const testWorkspace = "wsp_01jz0000000000000000000000"

var payloads = []string{
	`{"name":"plain"}`,
	`{ "spaced" : [1, 2 ,3],  "html":"<b>&amp;</b>" }`,
	`{"html":"\u003cb\u003e\u0026","mixed":"\u003C"}`,
	`{"text":"żółć 漢字 🚀 ` + "\u2028" + `","escaped":"\u00e9\n\"\\"}`,
	`{"big":123456789012345678901234567890.10,"exp":1E400,"neg":-0,"dup":1,"dup":2}`,
	`null`,
	`[]`,
}

func testSigner(t testing.TB) *Signer {
	t.Helper()
	seed := make([]byte, 32)
	for i := range seed {
		seed[i] = byte(i)
	}
	s, err := NewSigner(seed)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// chain builds a sealed batch, one event per payload, starting at seq from.
func chain(t testing.TB, s *Signer, from int64, payloads []string) ([]domain.Event, []Hash, domain.Checkpoint) {
	t.Helper()
	var prev Hash
	if from > 1 {
		prev = leafHash(Hash{7})
	}
	at := time.Date(2026, 1, 2, 3, 4, 5, 120_000_000, time.UTC)
	var events []domain.Event
	var hashes []Hash
	for i, p := range payloads {
		seq := from + int64(i)
		ev := domain.Event{
			ID: fmt.Sprintf("evt_%026d", seq), Type: "transfer.posted", SubjectType: "transfer",
			SubjectID: "trf_1", ActorID: "prn_1", Payload: json.RawMessage(p),
			OccurredAt: at.Add(time.Duration(i) * time.Microsecond), Seq: &seq, PrevHash: prev.String(),
		}
		prev = EventHash(testWorkspace, seq, prev, ev, []byte(p))
		ev.Hash = prev.String()
		events, hashes = append(events, ev), append(hashes, prev)
	}
	cp := domain.Checkpoint{
		WorkspaceID: testWorkspace, FromSeq: from, ToSeq: from + int64(len(payloads)) - 1,
		MerkleRoot: MerkleRoot(hashes).String(), HeadHash: prev.String(), CreatedAt: at.Add(time.Second),
	}
	if s != nil {
		if err := s.Sign(&cp); err != nil {
			t.Fatal(err)
		}
	}
	return events, hashes, cp
}

func buildVectors(t *testing.T) vectors {
	s := testSigner(t)
	events, hashes, cp := chain(t, s, 1, payloads)
	v := vectors{Comment: "Fields are encoded as an 8-byte big-endian length and their bytes. payload is the exact text that is hashed (UTF-8). Hashes are SHA-256. See docs/spec.md, Audit."}
	for i, ev := range events {
		prev, _ := ParseHash(ev.PrevHash)
		v.Events = append(v.Events, eventVector{
			testWorkspace, *ev.Seq, ev.PrevHash, ev.ID, ev.Type, ev.SubjectType, ev.SubjectID, ev.ActorID,
			FormatTime(ev.OccurredAt), payloads[i],
			hex.EncodeToString(EventMessage(testWorkspace, *ev.Seq, prev, ev, ev.Payload)), ev.Hash,
		})
	}
	for n := 1; n <= len(hashes); n++ {
		tree := merkleTree{Root: MerkleRoot(hashes[:n]).String()}
		for i := range n {
			tree.EventHashes = append(tree.EventHashes, hashes[i].String())
			tree.Paths = append(tree.Paths, MerklePath(hashes[:n], i))
		}
		v.Merkle = append(v.Merkle, tree)
	}
	msg, err := CheckpointMessage(cp)
	if err != nil {
		t.Fatal(err)
	}
	v.Signing.Seed, v.Signing.PublicKey, v.Signing.KeyID = hex.EncodeToString(s.key.Seed()), EncodePublicKey(s.PublicKey()), s.KeyID()
	v.Signing.Checkpoint, v.Signing.Message = cp, hex.EncodeToString(msg)
	v.Receipt = NewReceipt(events[4], []byte(payloads[4]), hashes, 4, cp)
	return v
}

func TestVectors(t *testing.T) {
	const path = "testdata/vectors.json"
	got, err := json.MarshalIndent(buildVectors(t), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	if *update {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("the format no longer matches the published vectors; existing chains and SDKs would break")
	}
	// The receipt in the file went through MarshalIndent, which rewrites event.payload.
	var v vectors
	if err := json.Unmarshal(want, &v); err != nil {
		t.Fatal(err)
	}
	pub, err := ParsePublicKey(v.Signing.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyReceipt(v.Receipt, []ed25519.PublicKey{pub}); err != nil {
		t.Errorf("published receipt: %v", err)
	}
}

func TestReceiptsSurviveJSON(t *testing.T) {
	s := testSigner(t)
	keys := []ed25519.PublicKey{s.PublicKey()}
	for _, from := range []int64{1, 42} {
		for n := 1; n <= len(payloads); n++ {
			events, hashes, cp := chain(t, s, from, payloads[:n])
			for i := range n {
				r := NewReceipt(events[i], []byte(payloads[i]), hashes, i, cp)
				unescaped := new(bytes.Buffer)
				enc := json.NewEncoder(unescaped)
				enc.SetEscapeHTML(false)
				if err := enc.Encode(r); err != nil {
					t.Fatal(err)
				}
				compact, _ := json.Marshal(r)
				indented, _ := json.MarshalIndent(r, "", "\t")
				for _, form := range [][]byte{compact, indented, unescaped.Bytes()} {
					back, err := ParseReceipt(form)
					if err != nil {
						t.Fatal(err)
					}
					if back.EventPayload != payloads[i] {
						t.Fatalf("payload %q came back as %q", payloads[i], back.EventPayload)
					}
					if err := VerifyReceipt(back, keys); err != nil {
						t.Errorf("event %d of %d from %d: %v", i, n, from, err)
					}
				}
			}
		}
	}
}

// Every single-byte change of the serialized receipt that changes its meaning must fail.
func TestAnyChangedByteFails(t *testing.T) {
	s := testSigner(t)
	keys := []ed25519.PublicKey{s.PublicKey()}
	events, hashes, cp := chain(t, s, 1, payloads)
	checked := 0
	for i := range events {
		good, err := json.Marshal(NewReceipt(events[i], []byte(payloads[i]), hashes, i, cp))
		if err != nil {
			t.Fatal(err)
		}
		var original domain.Receipt
		if err := json.Unmarshal(good, &original); err != nil {
			t.Fatal(err)
		}
		for pos := range good {
			for _, b := range []byte{good[pos] ^ 1, good[pos] ^ 0x20, '0', 'x', ' '} {
				if b == good[pos] {
					continue
				}
				bad := bytes.Clone(good)
				bad[pos] = b
				var r domain.Receipt
				if json.Unmarshal(bad, &r) != nil || reflect.DeepEqual(r, original) {
					continue // not a receipt, or only the case of a field name changed
				}
				checked++
				if VerifyReceipt(r, keys) == nil {
					t.Errorf("event %d: byte %d %q -> %q still verifies: …%s…", i, pos, good[pos], b, bad[max(0, pos-20):min(len(bad), pos+20)])
				}
			}
		}
	}
	if checked < 5000 {
		t.Errorf("only %d changes were checked", checked)
	}
	t.Logf("%d changed receipts refused", checked)
}

func TestReceiptTrust(t *testing.T) {
	s := testSigner(t)
	other, _ := NewSigner(bytes.Repeat([]byte{9}, 32))
	events, hashes, cp := chain(t, s, 1, payloads[:3])
	r := NewReceipt(events[1], []byte(payloads[1]), hashes, 1, cp)

	for name, c := range map[string]struct {
		keys []ed25519.PublicKey
		want error
	}{
		"no keys":     {nil, ErrUntrustedKey},
		"other key":   {[]ed25519.PublicKey{other.PublicKey()}, ErrUntrustedKey},
		"one of many": {[]ed25519.PublicKey{other.PublicKey(), s.PublicKey()}, nil},
	} {
		if err := VerifyReceipt(r, c.keys); !errors.Is(err, c.want) {
			t.Errorf("%s: got %v, want %v", name, err, c.want)
		}
	}
	unsigned := r
	unsigned.Checkpoint.KeyID, unsigned.Checkpoint.Signature = "", ""
	if err := VerifyReceipt(unsigned, []ed25519.PublicKey{s.PublicKey()}); !errors.Is(err, ErrUnsigned) {
		t.Errorf("unsigned: %v", err)
	}
	forged := r
	if err := other.Sign(&forged.Checkpoint); err != nil {
		t.Fatal(err)
	}
	forged.Checkpoint.KeyID = s.KeyID()
	if err := VerifyReceipt(forged, []ed25519.PublicKey{s.PublicKey()}); !errors.Is(err, ErrBadSignature) {
		t.Errorf("forged: %v", err)
	}
	extra, _ := json.Marshal(r)
	if _, err := ParseReceipt(append(extra, "{}"...)); err == nil {
		t.Error("trailing data was accepted")
	}
}

func TestParseSignerDoesNotEchoTheKey(t *testing.T) {
	for _, bad := range []string{"not base64 secret!", "c2VjcmV0"} {
		if _, err := ParseSigner(bad); err == nil || bytes.Contains([]byte(err.Error()), []byte(bad)) {
			t.Errorf("ParseSigner: %v", err)
		}
	}
}

// Two readers of one file must see the same receipt, or a forged event could be shown next to
// a genuine one that verifies.
func TestAmbiguousKeysAreRefused(t *testing.T) {
	s := testSigner(t)
	dup := `{"a":1,"a":2,"A":3}` // allowed inside the payload, which is hashed as it is
	events, hashes, cp := chain(t, s, 1, []string{dup, dup, dup})
	good, err := json.Marshal(NewReceipt(events[0], []byte(dup), hashes, 0, cp))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseReceipt(good); err != nil {
		t.Fatal(err)
	}
	for _, c := range [][2]string{
		{`{"version"`, `{"Event":{},"version"`},
		{`{"version"`, `{"event":{},"version"`},
		{`{"version"`, `{"\u0065vent":{},"version"`},
		{`"actor_id"`, `"Actor_id"`},
		{`"actor_id"`, `"actor_id":"forged","actor_id"`},
		{`"side"`, `"side":"left","side"`},
		{`"to_seq"`, `"to_ſeq"`},
		{`"to_seq"`, `"to_seq":9,"to_seq"`},
	} {
		bad := bytes.Replace(good, []byte(c[0]), []byte(c[1]), 1)
		if bytes.Equal(bad, good) {
			t.Fatalf("%s is not in the receipt", c[0])
		}
		if _, err := ParseReceipt(bad); err == nil {
			t.Errorf("%s was accepted", c[1])
		}
	}
}
