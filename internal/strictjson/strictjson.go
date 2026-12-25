// Package strictjson decodes JSON objects without encoding/json's leniencies. Case-insensitive
// names, duplicate keys and ignored trailing data can each hide what a caller really asked
// for, which is not acceptable where money moves.
package strictjson

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
)

const maxDepth = 32

// Decode decodes one JSON object into dst, a pointer to a struct. It first checks the document
// against dst's type: known names, no duplicates, amounts and times as strings. Errors are
// *domain.Error with the path of the field.
func Decode(data []byte, dst any) error {
	if err := check(data, reflect.TypeOf(dst).Elem()); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber() // large integers in metadata keep their exact value
	if err := dec.Decode(dst); err != nil {
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) {
			return domain.Invalid("%s: a JSON %s is not accepted here", typeErr.Field, typeErr.Value).With("field", typeErr.Field)
		}
		return domain.Invalid("the input is not valid: %v", err)
	}
	return nil
}

// Check reports whether data is exactly one JSON object without duplicate keys at any depth.
// Any names are allowed.
func Check(data []byte) error { return check(data, nil) }

func check(data []byte, t reflect.Type) error {
	if len(bytes.TrimSpace(data)) == 0 {
		return domain.Invalid("a JSON object is required")
	}
	if !utf8.Valid(data) {
		return domain.Invalid("the input is not valid UTF-8")
	}
	c := checker{dec: json.NewDecoder(bytes.NewReader(data))}
	c.dec.UseNumber()
	tok, err := c.next(nil)
	if err != nil {
		return err
	}
	if tok != json.Delim('{') {
		return domain.Invalid("the input must be a JSON object")
	}
	if err := c.object(t, nil, 1); err != nil {
		return err
	}
	if _, err := c.dec.Token(); err != io.EOF {
		return domain.Invalid("the input has data after the JSON object")
	}
	return nil
}

var (
	amountType = reflect.TypeFor[domain.Amount]()
	timeType   = reflect.TypeFor[time.Time]()
)

type checker struct{ dec *json.Decoder }

// path is where the checker is in the document. It is a list of parents and becomes text only
// for an error, because building the text of every element would let one long key above a long
// array cost quadratic time.
type path struct {
	parent *path
	name   string // of an object member
	index  int    // of an array element, when name is not used
	array  bool
}

const maxName = 64 // characters of one key shown in an error

func (p *path) String() string {
	var steps []*path
	for ; p != nil; p = p.parent {
		steps = append(steps, p)
	}
	var b strings.Builder
	for i, step := range slices.Backward(steps) {
		if step.array {
			fmt.Fprintf(&b, "[%d]", step.index)
			continue
		}
		if i < len(steps)-1 {
			b.WriteByte('.')
		}
		b.WriteString(shorten(step.name))
	}
	return b.String()
}

func shorten(name string) string {
	n := 0
	for i := range name {
		if n == maxName {
			return name[:i] + "…"
		}
		n++
	}
	return name
}

func fieldError(at *path, format string, args ...any) error {
	msg := fmt.Sprintf(format, args...)
	if at == nil {
		return domain.Invalid("%s", msg)
	}
	field := at.String()
	return domain.Invalid("%s: %s", field, msg).With("field", field)
}

func (c checker) next(at *path) (json.Token, error) {
	tok, err := c.dec.Token()
	if err != nil {
		return nil, domain.Invalid("the input is not valid JSON")
	}
	switch v := tok.(type) {
	case string:
		// PostgreSQL text cannot hold NUL.
		if strings.ContainsRune(v, 0) {
			return nil, fieldError(at, "text must not contain the NUL character")
		}
	case json.Number:
		if _, err := strconv.ParseFloat(v.String(), 64); err != nil || len(v) > 100 {
			return nil, fieldError(at, "the number is out of range")
		}
	}
	return tok, nil
}

// value checks one value against t. t is nil where any JSON is allowed.
func (c checker) value(t reflect.Type, at *path, depth int) error {
	tok, err := c.next(at)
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
			return fieldError(at, `amounts must be strings of minor units, for example "1250"`)
		}
		if _, err := domain.ParseAmount(s); err != nil {
			return fieldError(at, "%v", err)
		}
		return nil
	case timeType:
		s, ok := tok.(string)
		if !ok {
			return fieldError(at, "times must be RFC 3339 strings")
		}
		if _, err := time.Parse(time.RFC3339, s); err != nil {
			return fieldError(at, "times must be RFC 3339, for example 2026-01-31T09:00:00Z")
		}
		return nil
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil // the decoder reports a scalar of the wrong type
	}
	if depth >= maxDepth {
		return fieldError(at, "JSON is nested more than %d levels deep", maxDepth)
	}
	if delim == '{' {
		return c.object(t, at, depth+1)
	}
	var elem reflect.Type
	if t != nil && t.Kind() == reflect.Slice {
		elem = t.Elem()
	}
	for i := 0; c.dec.More(); i++ {
		if err := c.value(elem, &path{parent: at, index: i, array: true}, depth+1); err != nil {
			return err
		}
	}
	_, err = c.next(at)
	return err
}

// object checks members up to and including the closing brace.
func (c checker) object(t reflect.Type, at *path, depth int) error {
	seen := map[string]bool{}
	for c.dec.More() {
		tok, err := c.next(at)
		if err != nil {
			return err
		}
		name, ok := tok.(string)
		if !ok {
			return domain.Invalid("the input is not valid JSON")
		}
		child := &path{parent: at, name: name}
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
	_, err := c.next(at)
	return err
}

func jsonField(t reflect.Type, name string) reflect.Type {
	for f := range t.Fields() {
		tag, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if tag == name && tag != "-" && tag != "" {
			return f.Type
		}
		if f.Anonymous && tag == "" && f.Type.Kind() == reflect.Struct { // its fields belong to t
			if ft := jsonField(f.Type, name); ft != nil {
				return ft
			}
		}
	}
	return nil
}
