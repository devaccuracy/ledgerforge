package mcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/strictjson"
)

const jsonRPCInvalidRequest = -32600

// strictEnvelope checks each JSON-RPC message before the SDK reads it. The SDK would run every
// call of a batch, which the rate limit counts as one request, and would let the last of two
// "arguments" win, so what was checked could differ from what runs.
func strictEnvelope(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			next.ServeHTTP(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		var tooLarge *http.MaxBytesError
		switch {
		case errors.As(err, &tooLarge):
			refuseEnvelope(w, http.StatusRequestEntityTooLarge, "the request body is too large")
			return
		case err != nil:
			refuseEnvelope(w, http.StatusBadRequest, "the request body could not be read")
			return
		case bytes.HasPrefix(bytes.TrimSpace(body), []byte("[")):
			refuseEnvelope(w, http.StatusBadRequest, "batches are not accepted; send one JSON-RPC message in each request")
			return
		}
		if err := strictjson.Check(body); err != nil {
			refuseEnvelope(w, http.StatusBadRequest, domain.AsError(err).Message)
			return
		}
		r = r.Clone(r.Context())
		r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
		next.ServeHTTP(w, r)
	})
}

// refuseEnvelope answers with a JSON-RPC error. The id is null, because the message was not
// accepted far enough to trust its id.
func refuseEnvelope(w http.ResponseWriter, status int, message string) {
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": nil,
		"error": map[string]any{"code": jsonRPCInvalidRequest, "message": message}})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}
