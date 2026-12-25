package ledgerforge

import (
	"errors"
	"fmt"
	"strings"
)

const maxDigits = 36

func digits(s string) bool { return s != "" && strings.Trim(s, "0123456789") == "" }

func checkScale(scale int) error {
	if scale < 0 || scale > 18 {
		return errors.New("ledgerforge: scale must be from 0 to 18")
	}
	return nil
}

// ToMinorUnits converts a decimal string without rounding: ("12.50", 2) is "1250".
func ToMinorUnits(decimal string, scale int) (Amount, error) {
	if err := checkScale(scale); err != nil {
		return "", err
	}
	unsigned, negative := strings.CutPrefix(decimal, "-")
	whole, fraction, point := strings.Cut(unsigned, ".")
	if !digits(whole) || (point && !digits(fraction)) {
		return "", errors.New(`ledgerforge: not a plain decimal string such as "12.50"`)
	}
	if len(fraction) > scale {
		if strings.Trim(fraction[scale:], "0") != "" {
			return "", fmt.Errorf("ledgerforge: more than %d decimal places", scale)
		}
		fraction = fraction[:scale]
	}
	units := strings.TrimLeft(whole+fraction+strings.Repeat("0", scale-len(fraction)), "0")
	switch {
	case units == "":
		return "0", nil
	case len(units) > maxDigits:
		return "", fmt.Errorf("ledgerforge: more than %d digits", maxDigits)
	case negative:
		units = "-" + units
	}
	return Amount(units), nil
}

// FromMinorUnits converts minor units to a decimal string: ("1250", 2) is "12.50".
func FromMinorUnits(amount Amount, scale int) (string, error) {
	if err := checkScale(scale); err != nil {
		return "", err
	}
	units, negative := strings.CutPrefix(string(amount), "-")
	if !digits(units) || (units[0] == '0' && amount != "0") {
		return "", errors.New(`ledgerforge: not an integer string of minor units such as "1250"`)
	}
	if scale > 0 {
		if len(units) <= scale {
			units = strings.Repeat("0", scale+1-len(units)) + units
		}
		units = units[:len(units)-scale] + "." + units[len(units)-scale:]
	}
	if negative {
		units = "-" + units
	}
	return units, nil
}
