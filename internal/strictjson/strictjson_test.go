package strictjson

import (
	"runtime"
	"strings"
	"testing"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
)

type doc struct {
	Name     string         `json:"name"`
	Items    []item         `json:"items"`
	Metadata map[string]any `json:"metadata"`
}

type item struct {
	Amount domain.Amount `json:"amount"`
}

// The work is measured in allocated bytes, not in seconds, so a busy machine cannot fail the
// test. Building the path of every element took tens of gigabytes for these bodies.
func TestHostileBodiesAreCheap(t *testing.T) {
	const size = 1 << 20
	key := strings.Repeat("k", size/2)
	nested := strings.Repeat(`{"`+strings.Repeat("n", 16<<10)+`":`, 28)
	for name, body := range map[string]string{
		"long key above an array":   `{"metadata":{"` + key + `":[` + strings.Repeat("0,", size/4-100) + `0]}}`,
		"long key above an object":  `{"metadata":{"` + key + `":{` + distinctKeys(size/2-100) + `}}}`,
		"long keys at every level":  `{"metadata":` + nested + `[` + strings.Repeat("0,", size/4) + `0]` + strings.Repeat("}", 28) + `}`,
		"error at the end":          `{"metadata":{"` + key + `":[` + strings.Repeat("0,", size/4-100) + `"\u0000"]}}`,
		"many elements of one type": `{"items":[` + strings.Repeat(`{},`, size/3-10) + `{}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			var d doc
			err := Decode([]byte(body), &d)
			runtime.ReadMemStats(&after)
			if (err != nil) != (name == "error at the end") {
				t.Errorf("error %.200v", err)
			}
			if used := after.TotalAlloc - before.TotalAlloc; used > 512*uint64(len(body)) {
				t.Errorf("decoding %d bytes allocated %d MiB", len(body), used>>20)
			}
		})
	}
}

func distinctKeys(size int) string {
	var b strings.Builder
	for i := 0; b.Len() < size-20; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`"`)
		for n := i; ; n /= 26 {
			b.WriteByte(byte('a' + n%26))
			if n < 26 {
				break
			}
		}
		b.WriteString(`":0`)
	}
	return b.String()
}

func TestPaths(t *testing.T) {
	long := strings.Repeat("é", 5000)
	for body, want := range map[string]string{
		`{"items":[{"amount":"1"},{"amount":5}]}`:          "items[1].amount",
		`{"items":[{"fee":1}]}`:                            "items[0].fee",
		`{"metadata":{"a":[[1,{"b":1,"b":2}]]}}`:           "metadata.a[0][1].b",
		`{"metadata":{"a":"\u0000"}}`:                      "metadata.a",
		`{"extra":1}`:                                      "extra",
		`{"metadata":{"` + long + `":[0,{"x":"\u0000"}]}}`: "metadata." + strings.Repeat("é", 64) + "…[1].x",
	} {
		var d doc
		e := domain.AsError(Decode([]byte(body), &d))
		if e.Code != domain.CodeInvalidRequest || e.Details["field"] != want || !strings.HasPrefix(e.Message, want+": ") {
			t.Errorf("%.60s: %.200q %.200v", body, e.Message, e.Details)
		}
	}
	var d doc
	if e := domain.AsError(Decode([]byte(`{"`+long+`":1}`), &d)); len(e.Message) > 300 {
		t.Errorf("a long key gives a message of %d bytes", len(e.Message))
	}
}
