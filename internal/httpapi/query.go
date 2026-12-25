package httpapi

import (
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
)

// query reads parameters strictly: a misspelt filter must not silently return everything.
type query struct {
	values url.Values
	known  []string
	err    error
}

func parseQuery(raw string) (*query, error) {
	values, err := url.ParseQuery(raw)
	if err != nil {
		return nil, domain.Invalid("the query string is not valid")
	}
	for name, v := range values {
		if len(v) > 1 {
			return nil, domain.Invalid("query parameter %q appears more than once", name)
		}
		// An empty filter would otherwise mean no filter. The empty cursor is the first page.
		if v[0] == "" && name != "cursor" {
			return nil, domain.Invalid("query parameter %q is empty; give it a value or leave it out", name).With("parameter", name)
		}
	}
	return &query{values: values}, nil
}

func (q *query) fail(name, format string, args ...any) {
	if q.err == nil {
		q.err = domain.Invalid("query parameter %s "+format, append([]any{name}, args...)...).With("parameter", name)
	}
}

func (q *query) str(name string) string {
	q.known = append(q.known, name)
	return q.values.Get(name)
}

func (q *query) time(name string) *time.Time {
	s := q.str(name)
	if s == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		q.fail(name, "must be an RFC 3339 time, for example 2026-01-31T09:00:00Z")
		return nil
	}
	return &t
}

func (q *query) requiredTime(name string) time.Time {
	t := q.time(name)
	if t == nil {
		q.fail(name, "is required")
		return time.Time{}
	}
	return *t
}

func (q *query) version(name string) *int64 {
	s := q.str(name)
	if s == "" {
		return nil
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 {
		q.fail(name, "must be an integer, 0 or more")
		return nil
	}
	return &n
}

func enum[T ~string](q *query, name string, allowed ...T) T {
	v := T(q.str(name))
	if v != "" && !slices.Contains(allowed, v) {
		names := make([]string, len(allowed))
		for i, a := range allowed {
			names[i] = string(a)
		}
		q.fail(name, "must be one of %s", strings.Join(names, ", "))
	}
	return v
}

func (q *query) list() domain.ListOptions {
	o := domain.ListOptions{Cursor: q.str("cursor")}
	if s := q.str("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 {
			q.fail("limit", "must be a positive integer")
		}
		o.Limit = n
	}
	return o
}

// done reports the first problem, including parameters the route does not know.
func (q *query) done() error {
	if q.err != nil {
		return q.err
	}
	for name := range q.values {
		if !slices.Contains(q.known, name) {
			if len(q.known) == 0 {
				return domain.Invalid("this endpoint takes no query parameters, but got %q", name)
			}
			return domain.Invalid("unknown query parameter %q; this endpoint accepts %s", name, strings.Join(q.known, ", "))
		}
	}
	return nil
}
