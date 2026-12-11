// Package money implements exact minor-unit monetary arithmetic.
package money

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
)

var ErrOverflow = errors.New("amount exceeds the signed 64-bit range")

var exponents = map[string]int{
	"USD": 2, "EUR": 2, "GBP": 2, "JPY": 0, "KWD": 3, "BHD": 3,
	"CAD": 2, "AUD": 2, "CHF": 2, "NZD": 2, "SEK": 2, "NOK": 2,
	"DKK": 2, "SGD": 2, "HKD": 2, "INR": 2, "BRL": 2, "MXN": 2,
	"PLN": 2, "CZK": 2, "HUF": 2, "KRW": 0, "CLP": 0, "ISK": 0,
	"IDR": 2, "AED": 2, "SAR": 2, "ZAR": 2, "CNY": 2, "TWD": 2,
}

type Amount struct {
	Units    int64 `json:",string"`
	Currency string
}

func Exponent(currency string) (int, bool) { n, ok := exponents[currency]; return n, ok }

func Parse(currency, input string) (int64, error) {
	exponent, ok := Exponent(currency)
	if !ok {
		return 0, errors.New("unsupported currency")
	}
	return ParseDecimal(input, exponent)
}

func ParseDecimal(input string, exponent int) (int64, error) {
	s := strings.TrimSpace(input)
	if len(s) == 0 || len(s) > 64 || exponent < 0 || exponent > 9 {
		return 0, errors.New("invalid decimal amount")
	}
	negative := s[0] == '-'
	if negative || s[0] == '+' {
		s = s[1:]
	}
	whole, fraction, point := strings.Cut(s, ".")
	if whole == "" || (point && fraction == "") {
		return 0, errors.New("decimal amount requires digits")
	}
	for _, char := range whole + fraction {
		if char < '0' || char > '9' {
			return 0, errors.New("invalid decimal digit")
		}
	}
	if len(fraction) > exponent {
		if strings.Trim(fraction[exponent:], "0") != "" {
			return 0, errors.New("amount has fractional minor units")
		}
		fraction = fraction[:exponent]
	}
	digits := whole + fraction + strings.Repeat("0", exponent-len(fraction))
	if negative {
		digits = "-" + digits
	}
	units, err := strconv.ParseInt(digits, 10, 64)
	if err != nil {
		return 0, ErrOverflow
	}
	return units, nil
}

func Add(a, b int64) (int64, error) {
	if (b > 0 && a > math.MaxInt64-b) || (b < 0 && a < math.MinInt64-b) {
		return 0, ErrOverflow
	}
	return a + b, nil
}

func Sub(a, b int64) (int64, error) {
	if (b < 0 && a > math.MaxInt64+b) || (b > 0 && a < math.MinInt64+b) {
		return 0, ErrOverflow
	}
	return a - b, nil
}

func (a Amount) Add(b Amount) (Amount, error) {
	if a.Currency != b.Currency {
		return Amount{}, errors.New("currency mismatch")
	}
	sum, err := Add(a.Units, b.Units)
	return Amount{sum, a.Currency}, err
}

func Format(currency string, units int64) string {
	digits := strconv.FormatInt(units, 10)
	exponent, _ := Exponent(currency)
	if exponent == 0 {
		return digits
	}
	unsigned := strings.TrimPrefix(digits, "-")
	if len(unsigned) <= exponent {
		unsigned = strings.Repeat("0", exponent+1-len(unsigned)) + unsigned
	}
	at := len(unsigned) - exponent
	if units < 0 {
		return "-" + unsigned[:at] + "." + unsigned[at:]
	}
	return unsigned[:at] + "." + unsigned[at:]
}

type Fee struct {
	Numerator   int64  `json:",string"`
	Denominator int64  `json:",string"`
	Fixed       int64  `json:",string"`
	Min         *int64 `json:",string"`
	Max         *int64 `json:",string"`
	Rounding    string
	Credit      bool `json:",omitempty"`
}

func (f Fee) Validate() error {
	if f.Numerator < 0 || f.Denominator <= 0 || f.Fixed < 0 ||
		(f.Min != nil && *f.Min < 0) || (f.Max != nil && *f.Max < 0) ||
		(f.Min != nil && f.Max != nil && *f.Min > *f.Max) {
		return errors.New("invalid fee schedule")
	}
	switch f.Rounding {
	case "half_even", "half_up", "down":
		return nil
	default:
		return fmt.Errorf("unsupported rounding policy")
	}
}

func (f Fee) Expected(units int64) (int64, error) {
	if err := f.Validate(); err != nil {
		return 0, err
	}
	gross := new(big.Int).Abs(big.NewInt(units))
	n := new(big.Int).Mul(gross, big.NewInt(f.Numerator))
	d := big.NewInt(f.Denominator)
	amount, remainder := new(big.Int), new(big.Int)
	amount.QuoRem(n, d, remainder)
	half := remainder.Lsh(remainder, 1).Cmp(d)
	if f.Rounding != "down" && (half > 0 || (half == 0 && (f.Rounding == "half_up" || amount.Bit(0) == 1))) {
		amount.Add(amount, big.NewInt(1))
	}
	amount.Add(amount, big.NewInt(f.Fixed))
	if f.Min != nil && amount.Cmp(big.NewInt(*f.Min)) < 0 {
		amount.SetInt64(*f.Min)
	}
	if f.Max != nil && amount.Cmp(big.NewInt(*f.Max)) > 0 {
		amount.SetInt64(*f.Max)
	}
	if f.Credit {
		amount.Neg(amount)
	}
	if !amount.IsInt64() {
		return 0, ErrOverflow
	}
	return amount.Int64(), nil
}
