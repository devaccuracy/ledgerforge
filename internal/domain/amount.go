package domain

import (
	"bytes"
	"database/sql/driver"
	"fmt"
	"math/big"
	"strings"
)

// MaxAmountDigits bounds one amount. Counters have room for 10^24 such amounts.
const MaxAmountDigits = 36

// Amount is an exact integer number of minor units. The zero value is 0.
// It is a JSON string on the wire, because JSON numbers lose precision above 2^53.
// Amounts are immutable: arithmetic returns new values.
type Amount struct{ v *big.Int }

func NewAmount(n int64) Amount { return Amount{big.NewInt(n)} }

// ParseAmount accepts a canonical base-10 integer: no sign prefix "+", spaces,
// leading zeros, decimal point or exponent.
func ParseAmount(s string) (Amount, error) {
	digits := strings.TrimPrefix(s, "-")
	switch {
	case digits == "":
		return Amount{}, fmt.Errorf("amount is empty")
	case len(digits) > MaxAmountDigits:
		return Amount{}, fmt.Errorf("amount has more than %d digits", MaxAmountDigits)
	case digits[0] == '0' && s != "0":
		return Amount{}, fmt.Errorf("amount %q is not a canonical integer", s)
	}
	for _, c := range digits {
		if c < '0' || c > '9' {
			return Amount{}, fmt.Errorf("amount %q is not an integer number of minor units", s)
		}
	}
	return parseUnbounded(s)
}

func parseUnbounded(s string) (Amount, error) {
	v, ok := new(big.Int).SetString(s, 10)
	if !ok {
		return Amount{}, fmt.Errorf("amount %q is not an integer", s)
	}
	return Amount{v}, nil
}

func (a Amount) big() *big.Int {
	if a.v == nil {
		return new(big.Int)
	}
	return a.v
}

func (a Amount) Add(b Amount) Amount { return Amount{new(big.Int).Add(a.big(), b.big())} }
func (a Amount) Sub(b Amount) Amount { return Amount{new(big.Int).Sub(a.big(), b.big())} }
func (a Amount) Neg() Amount         { return Amount{new(big.Int).Neg(a.big())} }
func (a Amount) Cmp(b Amount) int    { return a.big().Cmp(b.big()) }
func (a Amount) Sign() int           { return a.big().Sign() }
func (a Amount) IsZero() bool        { return a.Sign() == 0 }
func (a Amount) String() string      { return a.big().String() }

// Display writes minor units for people and models: 3000000 with scale 2 is "30,000.00 USD".
// Use it in messages only; details and API fields keep exact minor units.
func (a Amount) Display(scale int, asset string) string {
	digits, negative := strings.CutPrefix(a.String(), "-")
	fraction := ""
	if scale > 0 {
		if missing := scale + 1 - len(digits); missing > 0 {
			digits = strings.Repeat("0", missing) + digits
		}
		digits, fraction = digits[:len(digits)-scale], "."+digits[len(digits)-scale:]
	}
	var b strings.Builder
	if negative {
		b.WriteByte('-')
	}
	for i, c := range digits {
		if i > 0 && (len(digits)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	return b.String() + fraction + " " + asset
}

// Min returns the smaller of a and b.
func (a Amount) Min(b Amount) Amount {
	if a.Cmp(b) <= 0 {
		return a
	}
	return b
}

func (a Amount) MarshalJSON() ([]byte, error) { return []byte(`"` + a.String() + `"`), nil }

// UnmarshalJSON accepts a string only, so a client cannot lose precision unnoticed.
func (a *Amount) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) < 2 || data[0] != '"' || data[len(data)-1] != '"' {
		return fmt.Errorf(`amounts must be strings of minor units, for example "1250"`)
	}
	v, err := ParseAmount(string(data[1 : len(data)-1]))
	if err != nil {
		return err
	}
	*a = v
	return nil
}

// Value and Scan move amounts through PostgreSQL numeric as text, never as floats.
func (a Amount) Value() (driver.Value, error) { return a.String(), nil }

func (a *Amount) Scan(src any) error {
	switch s := src.(type) {
	case nil:
		return fmt.Errorf("cannot scan NULL into Amount; use *Amount")
	case string:
		v, err := parseUnbounded(s)
		if err != nil {
			return err
		}
		*a = v
	case []byte:
		return a.Scan(string(s))
	case int64:
		*a = NewAmount(s)
	default:
		return fmt.Errorf("cannot scan %T into Amount", src)
	}
	return nil
}
