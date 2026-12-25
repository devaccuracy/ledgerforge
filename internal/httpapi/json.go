package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
)

const (
	maxBody     = 1 << 20
	maxJSONNest = 32
)

// readBody reads at most maxBody bytes.
func readBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return nil, domain.E(http.StatusRequestEntityTooLarge, domain.CodePayloadTooLarge,
			"the request body is larger than %d bytes", maxBody)
	}
	if err != nil {
		return nil, domain.Invalid("the request body could not be read")
	}
	return data, nil
}

// decodeStrict decodes one JSON object into dst, a pointer to a struct. encoding/json alone
// matches names case-insensitively, keeps the last of two duplicate keys and ignores
// trailing data. For a payment API each of those can hide what the caller really asked for,
// so the document is checked against dst's type first.
func decodeStrict(data []byte, dst any) error {
	if len(bytes.TrimSpace(data)) == 0 {
		return domain.Invalid("a JSON request body is required")
	}
	if !utf8.Valid(data) {
		return domain.Invalid("the request body is not valid UTF-8")
	}
	c := checker{dec: json.NewDecoder(bytes.NewReader(data))}
	c.dec.UseNumber()
	tok, err := c.next("")
	if err != nil {
		return err
	}
	if tok != json.Delim('{') {
		return domain.Invalid("the request body must be a JSON object")
	}
	if err := c.object(reflect.TypeOf(dst).Elem(), "", 1); err != nil {
		return err
	}
	if _, err := c.dec.Token(); err != io.EOF {
		return domain.Invalid("the request body has data after the JSON object")
	}

	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber() // large integers in metadata keep their exact value
	if err := dec.Decode(dst); err != nil {
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) {
			return domain.Invalid("%s: a JSON %s is not accepted here", typeErr.Field, typeErr.Value).With("field", typeErr.Field)
		}
		return domain.Invalid("the request body is not valid: %v", err)
	}
	return nil
}

var (
	amountType = reflect.TypeFor[domain.Amount]()
	timeType   = reflect.TypeFor[time.Time]()
)

type checker struct{ dec *json.Decoder }

func fieldError(path, format string, args ...any) error {
	msg := fmt.Sprintf(format, args...)
	if path == "" {
		return domain.Invalid("%s", msg)
	}
	return domain.Invalid("%s: %s", path, msg).With("field", path)
}

func (c checker) next(path string) (json.Token, error) {
	tok, err := c.dec.Token()
	if err != nil {
		return nil, domain.Invalid("the request body is not valid JSON")
	}
	switch v := tok.(type) {
	case string:
		// PostgreSQL text cannot hold NUL.
		if strings.ContainsRune(v, 0) {
			return nil, fieldError(path, "text must not contain the NUL character")
		}
	case json.Number:
		if _, err := strconv.ParseFloat(v.String(), 64); err != nil || len(v) > 100 {
			return nil, fieldError(path, "the number is out of range")
		}
	}
	return tok, nil
}

// value checks one value against t. t is nil where any JSON is allowed.
func (c checker) value(t reflect.Type, path string, depth int) error {
	tok, err := c.next(path)
	if err != nil {
		return err
	}
	for t != nil && t.Kind() == reflect.Pointer {
		if tok == nil {
			return nil
		}
		t = t.Elem()
	}
	switch t {
	case amountType:
		s, ok := tok.(string)
		if !ok {
			return fieldError(path, `amounts must be strings of minor units, for example "1250"`)
		}
		if _, err := domain.ParseAmount(s); err != nil {
			return fieldError(path, "%v", err)
		}
		return nil
	case timeType:
		s, ok := tok.(string)
		if !ok {
			return fieldError(path, "times must be RFC 3339 strings")
		}
		if _, err := time.Parse(time.RFC3339, s); err != nil {
			return fieldError(path, "times must be RFC 3339, for example 2026-01-31T09:00:00Z")
		}
		return nil
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil // the decoder reports a scalar of the wrong type
	}
	if depth >= maxJSONNest {
		return fieldError(path, "JSON is nested more than %d levels deep", maxJSONNest)
	}
	if delim == '{' {
		return c.object(t, path, depth+1)
	}
	var elem reflect.Type
	if t != nil && t.Kind() == reflect.Slice {
		elem = t.Elem()
	}
	for i := 0; c.dec.More(); i++ {
		if err := c.value(elem, fmt.Sprintf("%s[%d]", path, i), depth+1); err != nil {
			return err
		}
	}
	_, err = c.next(path)
	return err
}

// object checks members up to and including the closing brace.
func (c checker) object(t reflect.Type, path string, depth int) error {
	seen := map[string]bool{}
	for c.dec.More() {
		tok, err := c.next(path)
		if err != nil {
			return err
		}
		name, ok := tok.(string)
		if !ok {
			return domain.Invalid("the request body is not valid JSON")
		}
		child := name
		if path != "" {
			child = path + "." + name
		}
		if seen[name] {
			return fieldError(child, "the field appears more than once")
		}
		seen[name] = true
		var ft reflect.Type
		if t != nil && t.Kind() == reflect.Struct {
			if ft = jsonField(t, name); ft == nil {
				return fieldError(child, "unknown field")
			}
		}
		if err := c.value(ft, child, depth); err != nil {
			return err
		}
	}
	_, err := c.next(path)
	return err
}

func jsonField(t reflect.Type, name string) reflect.Type {
	for f := range t.Fields() {
		tag, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if tag == name && tag != "-" && tag != "" {
			return f.Type
		}
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false) // event payloads must keep the exact bytes that were hashed
	if err := enc.Encode(v); err != nil {
		return fmt.Errorf("encode response: %w", err)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes()) // the client may be gone; there is nobody left to tell
	return nil
}
