package money

import (
	"errors"
	"math"
	"testing"
	"testing/quick"
)

func TestExactParsing(t *testing.T) {
	cases := []struct {
		currency, input string
		want            int64
		invalid         bool
	}{
		{"USD", "-92233720368547758.08", math.MinInt64, false},
		{"USD", "92233720368547758.07", math.MaxInt64, false},
		{"USD", "92233720368547758.08", 0, true},
		{"USD", "1.001", 0, true}, {"EUR", "1e3", 0, true}, {"GBP", "1,200.00", 0, true},
		{"JPY", "42.000", 42, false}, {"JPY", "42.01", 0, true}, {"KWD", "-1.250", -1250, false},
		{"USD", "-0.00", 0, false}, {"ZZZ", "1", 0, true}, {"USD", "1.", 0, true},
	}
	for _, item := range cases {
		got, err := Parse(item.currency, item.input)
		if got != item.want || (err != nil) != item.invalid {
			t.Errorf("Parse(%q,%q) = %d, %v", item.currency, item.input, got, err)
		}
	}
}

func TestArithmeticBounds(t *testing.T) {
	if _, err := Add(math.MaxInt64, 1); !errors.Is(err, ErrOverflow) {
		t.Fatal(err)
	}
	if _, err := Sub(math.MinInt64, 1); !errors.Is(err, ErrOverflow) {
		t.Fatal(err)
	}
	if _, err := Sub(0, math.MinInt64); !errors.Is(err, ErrOverflow) {
		t.Fatal(err)
	}
	if got, err := Sub(math.MinInt64, math.MinInt64); got != 0 || err != nil {
		t.Fatal(got, err)
	}
	if _, err := (Amount{1, "USD"}).Add(Amount{1, "EUR"}); err == nil {
		t.Fatal("cross-currency addition accepted")
	}
}

func TestFeeRounding(t *testing.T) {
	for _, tc := range []struct {
		rounding    string
		value, want int64
	}{
		{"half_even", 5, 2}, {"half_even", 7, 4}, {"half_up", -5, 3}, {"down", -7, 3},
	} {
		fee := Fee{Numerator: 1, Denominator: 2, Rounding: tc.rounding}
		if got, err := fee.Expected(tc.value); got != tc.want || err != nil {
			t.Fatal(tc, got, err)
		}
	}
	high := int64(42)
	fee := Fee{Numerator: math.MaxInt64, Denominator: 1, Max: &high, Rounding: "half_even"}
	if got, err := fee.Expected(math.MinInt64); got != high || err != nil {
		t.Fatal(got, err)
	}
	fee.Credit = true
	if got, err := fee.Expected(math.MinInt64); got != -high || err != nil {
		t.Fatal(got, err)
	}
	fee.Max = nil
	if _, err := fee.Expected(math.MinInt64); !errors.Is(err, ErrOverflow) {
		t.Fatal(err)
	}
}

func TestMoneyRoundTrip(t *testing.T) {
	prop := func(value int64) bool {
		for _, currency := range []string{"USD", "EUR", "GBP", "JPY", "KWD"} {
			if got, err := Parse(currency, Format(currency, value)); got != value || err != nil {
				return false
			}
		}
		return true
	}
	if err := quick.Check(prop, &quick.Config{MaxCount: 1500}); err != nil {
		t.Fatal(err)
	}
}

func FuzzParse(f *testing.F) {
	for _, s := range []string{"-0.00", "1.2", "9223372036854775807", "NaN", "-92233720368547758.08"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, input string) {
		units, err := Parse("USD", input)
		if err != nil {
			return
		}
		again, err := Parse("USD", Format("USD", units))
		if err != nil || again != units {
			t.Fatal(units, again, err)
		}
	})
}
