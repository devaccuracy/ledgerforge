/*
Copyright 2026 LedgerForge Contributors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package model

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"
	"testing/quick"
	"time"
)

func TestChainV1Golden(t *testing.T) {
	row := ChainRow{TransactionID: "txn_1", Source: "bln_a", Destination: "bln_b", Amount: "100", PreciseAmount: "10000", Currency: "USD", Status: "APPLIED", Reference: "ref_1", CreatedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	const expected = "52d9d82497b0850917fc358c57edef9c6aef97ce749e3f093404ebe6e855cd8e"
	hash, err := ComputeChainHashVersion(1, ChainGenesisHash, row)
	if err != nil || hash != expected {
		t.Fatalf("v1 changed: %s %v", hash, err)
	}
}

func TestChainV3CoversEveryField(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 123456000, time.UTC)
	row := ChainRow{ID: "123", TransactionID: "txn", Source: "a", Destination: "b", Amount: "1.00000000000000000001", PreciseAmount: "100000000000000000001", Precision: "100000000000000000000", Rate: "1", Currency: "USD", Status: "APPLIED", Reference: "ref", ParentTransaction: "parent", EffectiveDate: &at, CreatedAt: at}
	base, _ := ComputeChainHashVersion(3, ChainGenesisHash, row)
	for i := 0; i < reflect.TypeOf(row).NumField(); i++ {
		changed := row
		f := reflect.ValueOf(&changed).Elem().Field(i)
		switch f.Kind() {
		case reflect.String:
			f.SetString(f.String() + "|changed")
		case reflect.Pointer:
			later := at.Add(time.Second)
			f.Set(reflect.ValueOf(&later))
		case reflect.Struct:
			f.Set(reflect.ValueOf(at.Add(time.Second)))
		default:
			t.Fatalf("untested field %s", reflect.TypeOf(row).Field(i).Name)
		}
		hash, err := ComputeChainHashVersion(3, ChainGenesisHash, changed)
		if err != nil || hash == base {
			t.Fatalf("field %s not committed", reflect.TypeOf(row).Field(i).Name)
		}
	}
	local := row
	zone := time.FixedZone("test", 5*3600)
	local.CreatedAt = at.In(zone)
	effective := at.In(zone)
	local.EffectiveDate = &effective
	hash, _ := ComputeChainHashVersion(3, ChainGenesisHash, local)
	if hash != base {
		t.Fatal("timezone changed commitment")
	}
	if _, err := ComputeChainHashVersion(99, ChainGenesisHash, row); err == nil {
		t.Fatal("unknown version accepted")
	}
}

func TestChainV2DelimiterProperty(t *testing.T) {
	property := func(a, b, c string) bool {
		first := ChainRow{Source: a + "|" + b, Destination: c}
		second := ChainRow{Source: a, Destination: b + "|" + c}
		// The old encoding cannot distinguish these field boundaries.
		if ComputeChainHash(ChainGenesisHash, first) != ComputeChainHash(ChainGenesisHash, second) {
			return false
		}
		h1, _ := ComputeChainHashVersion(2, ChainGenesisHash, first)
		h2, _ := ComputeChainHashVersion(2, ChainGenesisHash, second)
		return h1 != h2
	}
	if err := quick.Check(property, &quick.Config{MaxCount: 500}); err != nil {
		t.Fatal(err)
	}
}

func FuzzChainV2Encoding(f *testing.F) {
	f.Add("a|b", "c", "1000000000000000000000.0001")
	f.Add("", "\x00|é", "0")
	f.Fuzz(func(t *testing.T, source, destination, amount string) {
		row := ChainRow{Source: source, Destination: destination, Amount: amount}
		first, err := ComputeChainHashVersion(2, ChainGenesisHash, row)
		second, err2 := ComputeChainHashVersion(2, ChainGenesisHash, row)
		if err != nil || err2 != nil || first != second || len(first) != 64 {
			t.Fatal("unstable encoding")
		}
	})
}

func TestChainV2GoldenRemainsVerifiable(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 123456000, time.UTC)
	row := ChainRow{ID: "123", TransactionID: "txn", Source: "a", Destination: "b", Amount: "1.00000000000000000001", PreciseAmount: "100000000000000000001", Precision: "100000000000000000000", Rate: "1", Currency: "USD", Status: "APPLIED", Reference: "ref", ParentTransaction: "parent", EffectiveDate: &at, CreatedAt: at}
	hash, err := ComputeChainHashVersion(2, ChainGenesisHash, row)
	if err != nil || hash != "d2f09c7c672f103995ad972dda4e61ed901bc1b220c1ebcfe5e5f04c74f590fe" {
		t.Fatalf("v2 changed: %s %v", hash, err)
	}
	row.OverdraftLimit = "5"
	row.QueueAction = "COMMIT"
	row.ExecutionControls = `{"allow_overdraft":true}`
	row.ScheduledFor = &at
	withControls, err := ComputeChainHashVersion(2, ChainGenesisHash, row)
	if err != nil || hash != withControls {
		t.Fatal("new fields changed historic v2 commitment")
	}
}

func TestChainV4CoversEveryProvenanceField(t *testing.T) {
	if CurrentChainVersion != 4 {
		t.Fatalf("expected CurrentChainVersion=4, got %d", CurrentChainVersion)
	}
	at := time.Date(2026, 1, 2, 3, 4, 5, 123456000, time.UTC)
	baseProv := TransactionProvenance{
		InitiatorKeyID:    "key_agent_1",
		DelegationRootID:  "key_root_1",
		PolicyAdmissionID: "adm_123",
		PolicyVersion:     7,
		ApproverKeyID:     "key_human_approver",
		IntentHash:        "sha256:abcdef0123456789",
		TaskID:            "task_42",
	}
	encodeControls := func(p *TransactionProvenance) string {
		b, err := json.Marshal(ExecutionControls{
			EconomicVersion: 1,
			AllowOverdraft:  true,
			Provenance:      p,
		})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	baseRow := ChainRow{
		ID:                "123",
		TransactionID:     "txn_kya",
		Source:            "bln_a",
		Destination:       "bln_b",
		Amount:            "100",
		PreciseAmount:     "10000",
		Precision:         "100",
		Rate:              "1",
		Currency:          "USD",
		Status:            "APPLIED",
		Reference:         "ref_kya",
		ParentTransaction: "parent_kya",
		EffectiveDate:     &at,
		CreatedAt:         at,
		ExecutionControls: encodeControls(&baseProv),
	}

	baseV4, err := ComputeChainHashVersion(4, ChainGenesisHash, baseRow)
	if err != nil || len(baseV4) != 64 {
		t.Fatalf("v4 hash failed: %s %v", baseV4, err)
	}
	// Determinism check.
	againV4, err := ComputeChainHashVersion(4, ChainGenesisHash, baseRow)
	if err != nil || againV4 != baseV4 {
		t.Fatalf("v4 hash not deterministic: %s vs %s (%v)", baseV4, againV4, err)
	}
	// Domain separation from v3 (both with provenance and without provenance).
	baseV3, err := ComputeChainHashVersion(3, ChainGenesisHash, baseRow)
	if err != nil || baseV3 == baseV4 {
		t.Fatalf("v4 must be domain-separated from v3: v3=%s v4=%s err=%v", baseV3, baseV4, err)
	}
	noProvRow := baseRow
	noProvRow.ExecutionControls = encodeControls(nil)
	noProvV3, err := ComputeChainHashVersion(3, ChainGenesisHash, noProvRow)
	if err != nil {
		t.Fatal(err)
	}
	noProvV4, err := ComputeChainHashVersion(4, ChainGenesisHash, noProvRow)
	if err != nil || noProvV4 == noProvV3 {
		t.Fatalf("v4 without provenance must still be domain-separated from v3: v3=%s v4=%s err=%v", noProvV3, noProvV4, err)
	}

	// Mutating every single field of TransactionProvenance must change both
	// CanonicalChainV4 bytes and the v4 hash.
	provType := reflect.TypeOf(baseProv)
	for i := 0; i < provType.NumField(); i++ {
		mutated := baseProv
		f := reflect.ValueOf(&mutated).Elem().Field(i)
		switch f.Kind() {
		case reflect.String:
			f.SetString(f.String() + "_tampered")
		case reflect.Int64:
			f.SetInt(f.Int() + 1)
		default:
			t.Fatalf("untested provenance field %s", provType.Field(i).Name)
		}
		mutatedRow := baseRow
		mutatedRow.ExecutionControls = encodeControls(&mutated)
		if bytes.Equal(CanonicalChainV4(ChainGenesisHash, baseRow), CanonicalChainV4(ChainGenesisHash, mutatedRow)) {
			t.Fatalf("CanonicalChainV4 did not change when %s was mutated", provType.Field(i).Name)
		}
		mutatedHash, err := ComputeChainHashVersion(4, ChainGenesisHash, mutatedRow)
		if err != nil || mutatedHash == baseV4 {
			t.Fatalf("v4 hash did not change when %s was mutated", provType.Field(i).Name)
		}
	}
}

func TestChainV1V2V3UnchangedByV4Addition(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 123456000, time.UTC)
	row := ChainRow{
		ID:                "123",
		TransactionID:     "txn_1",
		Source:            "bln_a",
		Destination:       "bln_b",
		Amount:            "100",
		PreciseAmount:     "10000",
		Precision:         "100",
		Rate:              "1",
		Currency:          "USD",
		Status:            "APPLIED",
		Reference:         "ref_1",
		ParentTransaction: "parent_1",
		EffectiveDate:     &at,
		CreatedAt:         at,
		ExecutionControls: `{"economic_version":1}`,
	}
	v1Base, err := ComputeChainHashVersion(1, ChainGenesisHash, row)
	if err != nil {
		t.Fatal(err)
	}
	v2Base, err := ComputeChainHashVersion(2, ChainGenesisHash, row)
	if err != nil {
		t.Fatal(err)
	}
	v3Base, err := ComputeChainHashVersion(3, ChainGenesisHash, row)
	if err != nil {
		t.Fatal(err)
	}
	v4Base, err := ComputeChainHashVersion(4, ChainGenesisHash, row)
	if err != nil {
		t.Fatal(err)
	}
	if v1Base == v2Base || v2Base == v3Base || v3Base == v4Base {
		t.Fatalf("versions must be domain-separated: v1=%s v2=%s v3=%s v4=%s", v1Base, v2Base, v3Base, v4Base)
	}

	// Adding KYA provenance into ExecutionControls must leave v1 and v2 identical.
	withProv := row
	withProv.ExecutionControls = `{"economic_version":1,"provenance":{"initiator_key_id":"key_1","policy_admission_id":"adm_1","policy_version":2}}`
	v1Prov, err := ComputeChainHashVersion(1, ChainGenesisHash, withProv)
	if err != nil || v1Prov != v1Base {
		t.Fatalf("v1 changed when provenance was added: %s vs %s (%v)", v1Prov, v1Base, err)
	}
	v2Prov, err := ComputeChainHashVersion(2, ChainGenesisHash, withProv)
	if err != nil || v2Prov != v2Base {
		t.Fatalf("v2 changed when provenance was added: %s vs %s (%v)", v2Prov, v2Base, err)
	}
	// Historical v3 payload with identical ExecutionControls stays byte-for-byte identical.
	v3Again, err := ComputeChainHashVersion(3, ChainGenesisHash, row)
	if err != nil || v3Again != v3Base {
		t.Fatalf("v3 changed: %s vs %s (%v)", v3Again, v3Base, err)
	}
}

func TestChainV4ProvenanceDelimiterProperty(t *testing.T) {
	property := func(a, b, c string) bool {
		enc := func(initKey, rootKey string) string {
			raw, err := json.Marshal(ExecutionControls{
				EconomicVersion: 1,
				Provenance: &TransactionProvenance{
					InitiatorKeyID:   initKey,
					DelegationRootID: rootKey,
				},
			})
			if err != nil {
				return ""
			}
			return string(raw)
		}
		first := ChainRow{ExecutionControls: enc(a+"|"+b, c)}
		second := ChainRow{ExecutionControls: enc(a, b+"|"+c)}
		h1, err1 := ComputeChainHashVersion(4, ChainGenesisHash, first)
		h2, err2 := ComputeChainHashVersion(4, ChainGenesisHash, second)
		return err1 == nil && err2 == nil && h1 != h2
	}
	if err := quick.Check(property, &quick.Config{MaxCount: 500}); err != nil {
		t.Fatal(err)
	}
}
