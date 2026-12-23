package ledger

import (
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/shopspring/decimal"
)

// Sentinel errors, so callers can branch with errors.Is and map them to
// httpapi.ErrCodeInvalidRequest.
var (
	ErrUnknownCurrency = errors.New("unknown currency")
	ErrInvalidAmount   = errors.New("invalid amount")
)

// minorUnits is each currency's ISO 4217 exponent: how many decimal places
// its minor unit has. 10050 GBP = £100.50, but 1000 JPY = ¥1000 (no "sen").
var minorUnits = map[Currency]int32{
	GBP: 2,
	USD: 2,
	EUR: 2,
	JPY: 0,
}

// Exponent returns the number of decimal places in c's minor unit.
func (c Currency) Exponent() (int32, error) {
	exp, ok := minorUnits[c]
	if !ok {
		return 0, fmt.Errorf("%w: %q", ErrUnknownCurrency, string(c))
	}
	return exp, nil
}

// ParseAmount converts a decimal string such as "100.50" into minor units of
// c (10050 for GBP). It rejects non-numbers, amounts <= 0, more decimal places
// than c allows, and values too large for int64.
func ParseAmount(s string, c Currency) (int64, error) {
	exp, err := c.Exponent()
	if err != nil {
		return 0, err
	}
	// Reject exponent notation: "1e999999999" would make decimal allocate a
	// billion-digit number when we compare it below.
	if strings.ContainsAny(s, "eE") {
		return 0, fmt.Errorf("%w: %q must be a plain decimal", ErrInvalidAmount, s)
	}
	d, err := decimal.NewFromString(s)
	if err != nil {
		return 0, fmt.Errorf("%w: %q is not a number", ErrInvalidAmount, s)
	}
	if !d.IsPositive() {
		return 0, fmt.Errorf("%w: %q must be greater than zero", ErrInvalidAmount, s)
	}
	minor := d.Shift(exp) // move the decimal point: 100.50 -> 10050
	if !minor.IsInteger() {
		return 0, fmt.Errorf("%w: %q has more than %d decimal places for %s", ErrInvalidAmount, s, exp, c)
	}
	if minor.GreaterThan(decimal.NewFromInt(math.MaxInt64)) {
		return 0, fmt.Errorf("%w: %q is too large", ErrInvalidAmount, s)
	}
	return minor.IntPart(), nil
}

// FormatAmount renders minor units of c as a decimal string with exactly c's
// number of decimal places: 10050 GBP -> "100.50", 1000 JPY -> "1000",
// -500 GBP -> "-5.00" (ledger debits are negative).
func FormatAmount(minor int64, c Currency) (string, error) {
	exp, err := c.Exponent()
	if err != nil {
		return "", err
	}
	return decimal.New(minor, -exp).StringFixed(exp), nil // 10050 × 10⁻² = 100.50
}
