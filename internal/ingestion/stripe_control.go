// Stripe's payout reconciliation summary is grouped by reporting category and
// currency. It contains no account, reporting interval or individual payout ID.
package ingestion

import (
	"bytes"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/orivstelq/payment-reconciliation-workbench/internal/domain"
	"github.com/orivstelq/payment-reconciliation-workbench/internal/money"
)

const (
	MaxStripeSummaryBytes = 256 << 10
	maxStripeGroups       = 256
	maxStripeItems        = 200000
)

// StripeControl records arithmetic agreement between two files. The operator
// identifies the account and UTC interval [From, To). The summary cannot
// independently establish that scope, file authenticity or payout membership.
type StripeControl struct {
	Status, Reason                string
	AccountID                     int64
	From, To                      string
	ItemizedSHA256, SummarySHA256 string
	Groups                        []StripeControlGroup
}

type StripeControlGroup struct {
	Currency, Category string
	Expected, Actual   *StripeControlTotals
	Match              bool
}

type StripeControlTotals struct {
	Count           int64
	Gross, Fee, Net string
}

type stripeGroupKey struct{ currency, category string }

type stripeTotals struct {
	count           int64
	gross, fee, net big.Int
}

func (t *stripeTotals) export() *StripeControlTotals {
	if t == nil {
		return nil
	}
	return &StripeControlTotals{Count: t.count, Gross: t.gross.String(), Fee: t.fee.String(), Net: t.net.String()}
}

// A provider summary aggregates many item amounts. Reuse the money grammar,
// including precision checks, then allow exact totals wider than a single item.
func stripeSummaryAmount(currency, raw string) (*big.Int, error) {
	raw = strings.TrimSpace(raw)
	n, err := money.Parse(currency, raw)
	if err == nil {
		return big.NewInt(n), nil
	}
	if !errors.Is(err, money.ErrOverflow) {
		return nil, err
	}
	scale, _ := money.Exponent(currency)
	whole, fraction, _ := strings.Cut(raw, ".")
	if len(fraction) > scale {
		fraction = fraction[:scale]
	}
	value, ok := new(big.Int).SetString(whole+fraction+strings.Repeat("0", scale-len(fraction)), 10)
	if !ok {
		return nil, errors.New("invalid summary amount")
	}
	return value, nil
}

func stripeExpected(data []byte) (map[stripeGroupKey]*stripeTotals, error) {
	r := csv.NewReader(bytes.NewReader(data))
	r.FieldsPerRecord = 6
	fields, err := r.Read()
	if err != nil {
		return nil, errors.New("invalid Stripe summary header")
	}
	columns := make(map[string]int, len(fields))
	for i, f := range fields {
		columns[header(f)] = i
	}
	for _, name := range []string{"reporting_category", "currency", "count", "gross", "fee", "net"} {
		if _, ok := columns[name]; !ok {
			return nil, fmt.Errorf("Stripe summary requires the %s column", name)
		}
	}
	groups := make(map[stripeGroupKey]*stripeTotals)
	for {
		row, err := r.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil || len(groups) >= maxStripeGroups {
			return nil, errors.New("invalid Stripe summary CSV or group limit exceeded")
		}
		get := func(key string) string { return strings.TrimSpace(row[columns[key]]) }
		key := stripeGroupKey{strings.ToUpper(get("currency")), Ref(get("reporting_category"))}
		if key.category == "" {
			return nil, errors.New("invalid Stripe summary category")
		}
		if _, ok := groups[key]; ok {
			return nil, errors.New("duplicate Stripe summary currency and category")
		}
		count, err := strconv.ParseUint(get("count"), 10, 53)
		if err != nil {
			return nil, errors.New("invalid Stripe summary count")
		}
		t := &stripeTotals{count: int64(count)}
		for _, field := range []struct {
			name string
			out  *big.Int
		}{{"gross", &t.gross}, {"fee", &t.fee}, {"net", &t.net}} {
			value, err := stripeSummaryAmount(key.currency, get(field.name))
			if err != nil {
				return nil, fmt.Errorf("invalid Stripe summary %s: %w", field.name, err)
			}
			field.out.Set(value)
		}
		groups[key] = t
	}
	if len(groups) == 0 {
		return nil, errors.New("Stripe summary contains no groups")
	}
	return groups, nil
}

// CompareStripeSummary compares an entire parsed stripe_itemized upload with
// the independent payout_reconciliation.summary.2 file. No item date filter
// is appropriate: Stripe selects payouts using the payout's effective time.
func CompareStripeSummary(reader io.Reader, items []domain.Evidence, itemReport Result, account int64, from, to string) (*StripeControl, error) {
	start, startErr := time.Parse(time.DateOnly, from)
	end, endErr := time.Parse(time.DateOnly, to)
	digest, err := hex.DecodeString(itemReport.Digest)
	if reader == nil || account <= 0 || startErr != nil || endErr != nil || start.Year() < 1900 || !start.Before(end) ||
		len(digest) != sha256.Size || err != nil || hex.EncodeToString(digest) != itemReport.Digest {
		return nil, errors.New("invalid Stripe control account, UTC date interval or itemized digest")
	}
	if len(items) > maxStripeItems || itemReport.Rows > maxStripeItems {
		return nil, errors.New("Stripe itemized row limit exceeded")
	}
	data, err := io.ReadAll(io.LimitReader(reader, MaxStripeSummaryBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxStripeSummaryBytes {
		return nil, errors.New("Stripe summary exceeds 256 KiB")
	}
	expected, err := stripeExpected(data)
	if err != nil {
		return nil, err
	}
	control := &StripeControl{AccountID: account, From: from, To: to, ItemizedSHA256: itemReport.Digest,
		SummarySHA256: fmt.Sprintf("%x", sha256.Sum256(data)), Status: "verified"}
	unverified := func(reason string) {
		if control.Status != "unverified" {
			control.Status, control.Reason = "unverified", reason
		}
	}
	if itemReport.Errors != 0 || itemReport.Quarantined != 0 || len(items) == 0 ||
		itemReport.Rows != len(items) || itemReport.Accepted != len(items) {
		unverified("The itemized input has invalid, quarantined or missing rows.")
	}
	keys := make(map[stripeGroupKey]bool, len(expected))
	unknownCategory, invalidTotal := false, false
	for key, total := range expected {
		keys[key] = true
		if stripeCategories[key.category] == "" {
			unknownCategory = true
		}
		if new(big.Int).Sub(&total.gross, &total.fee).Cmp(&total.net) != 0 {
			invalidTotal = true
		}
	}
	if unknownCategory {
		unverified("The summary contains an unsupported reporting category.")
	}
	if invalidTotal {
		unverified("A summary row does not satisfy gross minus fee equals net.")
	}
	actual := make(map[stripeGroupKey]*stripeTotals)
	seen := make(map[string]bool, len(items))
	for _, item := range items {
		if item.Format != "stripe_itemized" || item.AccountID != 0 && item.AccountID != account {
			return nil, errors.New("Stripe control requires one account's itemized payout export")
		}
		if Ref(item.SourceID) == "" || seen[item.SourceID] {
			unverified("The itemized input has missing or repeated balance transaction identifiers.")
		}
		seen[item.SourceID] = true
		key := stripeGroupKey{item.Currency, item.SourceCategory}
		_, currencyOK := money.Exponent(key.currency)
		if !currencyOK || Ref(key.category) == "" {
			return nil, errors.New("invalid itemized currency or reporting category")
		}
		if item.Quarantined || stripeCategories[key.category] != item.Category || item.Category == "unsupported" || item.Payout == "" {
			unverified("The itemized input has unsupported, unverified or unattributed rows.")
		}
		if !keys[key] && len(keys) >= maxStripeGroups {
			return nil, errors.New("Stripe control group limit exceeded")
		}
		keys[key] = true
		t := actual[key]
		if t == nil {
			t = new(stripeTotals)
			actual[key] = t
		}
		t.count++
		t.gross.Add(&t.gross, big.NewInt(item.Gross))
		t.fee.Add(&t.fee, big.NewInt(item.Fee))
		net := big.NewInt(item.Net)
		if item.Category == "payout_initiated" {
			// The adapter stores payout net in bank cash direction.
			net.Neg(net)
		}
		if new(big.Int).Sub(big.NewInt(item.Gross), big.NewInt(item.Fee)).Cmp(net) != 0 {
			unverified("An itemized row has inconsistent gross, fee and net amounts.")
		}
		t.net.Add(&t.net, net)
	}
	for key := range keys {
		want, got := expected[key].export(), actual[key].export()
		match := want != nil && got != nil && *want == *got
		if !match && control.Status == "verified" {
			control.Status, control.Reason = "mismatch", "At least one currency and category group differs between the exports."
		}
		control.Groups = append(control.Groups, StripeControlGroup{Currency: key.currency, Category: key.category, Expected: want, Actual: got, Match: match})
	}
	sort.Slice(control.Groups, func(i, j int) bool {
		a, b := control.Groups[i], control.Groups[j]
		if a.Currency == b.Currency {
			return a.Category < b.Category
		}
		return a.Currency < b.Currency
	})
	return control, nil
}
