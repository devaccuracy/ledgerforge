package httpapi

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestLimiterIsBounded(t *testing.T) {
	now := time.Unix(1000, 0)
	l := newLimiter(1)
	l.now, l.max = func() time.Time { return now }, 3
	for i := range 100 {
		l.allow(fmt.Sprint(i))
	}
	if len(l.buckets) > 4 { // max, and one that all further keys share
		t.Errorf("%d buckets", len(l.buckets))
	}
	if _, ok := l.allow("another"); ok {
		t.Error("a full table lets every new key pass")
	}
	if _, ok := l.allow("0"); !ok {
		t.Error("a full table affects a key it knows")
	}
	now = now.Add(time.Hour)
	if _, ok := l.allow("another"); !ok {
		t.Error("the table does not recover")
	}

	known := newKeySet(3)
	for i := range 100 {
		known.add(strings.Repeat("x", i))
		if len(known.keys) > 3 {
			t.Fatalf("%d known keys", len(known.keys))
		}
	}
	if !known.has(strings.Repeat("x", 99)) || known.has("y") {
		t.Error("the set lost its latest key or knows a wrong one")
	}
}
