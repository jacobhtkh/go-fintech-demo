package ledger

import (
	"errors"
	"math"
	"testing"
)

func TestParseAmount(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		cur     Currency
		want    int64
		wantErr error // sentinel checked with errors.Is; nil means must succeed
	}{
		{name: "GBP two places", in: "100.50", cur: GBP, want: 10050},
		{name: "GBP one place", in: "100.5", cur: GBP, want: 10050},
		{name: "GBP whole", in: "100", cur: GBP, want: 10000},
		{name: "USD one cent", in: "0.01", cur: USD, want: 1},
		{name: "JPY whole yen", in: "1000", cur: JPY, want: 1000},
		{name: "JPY trailing zeros", in: "1.00", cur: JPY, want: 1},
		{name: "max int64", in: "92233720368547758.07", cur: GBP, want: math.MaxInt64},

		{name: "too many GBP places", in: "1.005", cur: GBP, wantErr: ErrInvalidAmount},
		{name: "any JPY places", in: "1.5", cur: JPY, wantErr: ErrInvalidAmount},
		{name: "zero", in: "0", cur: GBP, wantErr: ErrInvalidAmount},
		{name: "negative", in: "-5", cur: GBP, wantErr: ErrInvalidAmount},
		{name: "not a number", in: "abc", cur: GBP, wantErr: ErrInvalidAmount},
		{name: "empty", in: "", cur: GBP, wantErr: ErrInvalidAmount},
		{name: "exponent notation", in: "1e3", cur: GBP, wantErr: ErrInvalidAmount},
		{name: "huge exponent", in: "1e999999999", cur: GBP, wantErr: ErrInvalidAmount},
		{name: "one penny over max", in: "92233720368547758.08", cur: GBP, wantErr: ErrInvalidAmount},
		{name: "unknown currency", in: "5", cur: "XYZ", wantErr: ErrUnknownCurrency},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseAmount(tc.in, tc.cur)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("ParseAmount(%q, %s) error = %v, want %v", tc.in, tc.cur, err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("ParseAmount(%q, %s) = %d, want %d", tc.in, tc.cur, got, tc.want)
			}
		})
	}
}

func TestFormatAmount(t *testing.T) {
	tests := []struct {
		name    string
		in      int64
		cur     Currency
		want    string
		wantErr error
	}{
		{name: "GBP pence", in: 10050, cur: GBP, want: "100.50"},
		{name: "GBP pads zeros", in: 10000, cur: GBP, want: "100.00"},
		{name: "USD one cent", in: 1, cur: USD, want: "0.01"},
		{name: "JPY no decimals", in: 1000, cur: JPY, want: "1000"},
		{name: "negative debit", in: -500, cur: GBP, want: "-5.00"},
		{name: "zero balance", in: 0, cur: EUR, want: "0.00"},
		{name: "unknown currency", in: 5, cur: "XYZ", wantErr: ErrUnknownCurrency},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := FormatAmount(tc.in, tc.cur)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("FormatAmount(%d, %s) error = %v, want %v", tc.in, tc.cur, err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("FormatAmount(%d, %s) = %q, want %q", tc.in, tc.cur, got, tc.want)
			}
		})
	}
}

// TestAmountRoundTrip checks ParseAmount undoes FormatAmount for every
// supported currency and a spread of positive amounts, including the max.
func TestAmountRoundTrip(t *testing.T) {
	for cur := range minorUnits {
		for _, n := range []int64{1, 9, 10, 99, 100, 10050, 123456789, math.MaxInt64} {
			s, err := FormatAmount(n, cur)
			if err != nil {
				t.Fatalf("FormatAmount(%d, %s): %v", n, cur, err)
			}
			back, err := ParseAmount(s, cur)
			if err != nil || back != n {
				t.Errorf("%s: %d -> %q -> %d (err %v)", cur, n, s, back, err)
			}
		}
	}
}
