package api_test

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"testing"
)

// The SDKs verify receipts against their own copy of the server's vectors. It must not drift.
func TestSDKVectorsAreCurrent(t *testing.T) {
	want, err := os.ReadFile("../internal/proof/testdata/vectors.json")
	if errors.Is(err, fs.ErrNotExist) {
		t.Skip("internal/proof is not merged yet")
	}
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile("../sdk/testdata/vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Error("copy internal/proof/testdata/vectors.json to sdk/testdata and run the SDK tests")
	}
}
