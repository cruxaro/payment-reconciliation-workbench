// Package ingestion parses source reports into allowlisted financial evidence.
package ingestion

import (
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/orivstelq/payment-reconciliation-workbench/internal/domain"
	"github.com/orivstelq/payment-reconciliation-workbench/internal/money"
)

type Profile struct {
	Format     string
	Columns    map[string]string
	DateLayout string
	TimeZone   string
	AccountRef string
}

type Diagnostic struct {
	Row     int
	Code    string
	Message string
}

// NormalizationVersion identifies the parsing semantics used for an upload.
// Canonical per-record fingerprints remain comparable with older records.
const NormalizationVersion = 2

type Result struct {
	NormalizationVersion int    `json:",omitempty"`
	ProfileSHA256        string `json:",omitempty"`
	Digest               string
	Rows                 int
	Accepted             int
	Quarantined          int
	Errors               int
	Sample               []domain.Evidence
	Diagnostics          []Diagnostic
	BalanceChecks        []StatementBalance `json:",omitempty"`
	StripeControl        *StripeControl     `json:",omitempty"`
}

const MaxDiagnostics = 200

var referencePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$`)
var txPattern = regexp.MustCompile(`\bTX[A-Z0-9]+XT\b`)

var formats = map[string]string{
	"stripe_itemized": "processor", "stripe_balance": "processor", "payout_control": "processor",
	"adyen_settlement": "processor", "bank_csv": "bank", "camt053": "bank", "ledger_csv": "ledger",
}

func AccountType(format string) string { return formats[format] }

func Parse(reader io.Reader, profile Profile, maxRows int, emit func(domain.Evidence) error) (Result, error) {
	result := Result{Sample: []domain.Evidence{}, Diagnostics: []Diagnostic{}}
	if AccountType(profile.Format) == "" || maxRows < 1 {
		return result, errors.New("unsupported format or invalid row limit")
	}
	loc := time.UTC
	if profile.TimeZone != "" {
		var err error
		loc, err = time.LoadLocation(profile.TimeZone)
		if err != nil {
			return result, errors.New("invalid time zone")
		}
	}
	hash := sha256.New()
	source := io.TeeReader(reader, hash)
	accept := func(item domain.Evidence, err error) error {
		result.Rows++
		if result.Rows > maxRows {
			return errors.New("row limit exceeded")
		}
		if err != nil {
			result.Errors++
			result.add(result.Rows, "invalid_row", err.Error())
			return nil
		}
		item.Row, item.Format = result.Rows, profile.Format
		if item.SourceCategory == "" {
			item.SourceCategory = item.Category
		}
		item.Quarantined = item.Category == "unsupported"
		if item.Quarantined {
			result.Quarantined++
			result.add(result.Rows, "unsupported_category", "Evidence retained for review")
		} else {
			result.Accepted++
		}
		if len(result.Sample) < 12 {
			result.Sample = append(result.Sample, item)
		}
		return emit(item)
	}
	if profile.Format == "camt053" {
		if err := parseXML(source, profile, accept, func(check StatementBalance) {
			result.BalanceChecks = append(result.BalanceChecks, check)
		}); err != nil {
			return result, err
		}
	} else {
		decoder := csv.NewReader(source)
		headers, err := decoder.Read()
		if err != nil || len(headers) > 256 {
			return result, errors.New("invalid CSV header")
		}
		positions := make(map[string]int, len(headers))
		for i, h := range headers {
			key := header(h)
			if key == "" {
				return result, errors.New("empty CSV header")
			}
			if _, ok := positions[key]; ok {
				return result, errors.New("duplicate CSV header")
			}
			positions[key] = i
		}
		missing := validateHeaders(profile, positions)
		if missing != "" {
			return result, fmt.Errorf("missing required column %s", missing)
		}
		for name, mapped := range profile.Columns {
			if !referencePattern.MatchString(name) || len(mapped) > 128 {
				return result, errors.New("invalid column mapping")
			}
			if _, ok := positions[header(mapped)]; !ok {
				return result, fmt.Errorf("mapped column %s is missing", name)
			}
		}
		for {
			fields, err := decoder.Read()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return result, fmt.Errorf("malformed CSV near data record %d", result.Rows+1)
			}
			lookup := func(key string) string {
				if alias := profile.Columns[key]; alias != "" {
					key = alias
				}
				if position, ok := positions[header(key)]; ok {
					return strings.TrimSpace(fields[position])
				}
				return ""
			}
			item, parseErr := parseRow(profile, loc, lookup)
			if err := accept(item, parseErr); err != nil {
				return result, err
			}
		}
	}
	if result.Rows == 0 {
		return result, errors.New("report contains no data records")
	}
	result.Digest = hex.EncodeToString(hash.Sum(nil))
	// encoding/json sorts string map keys. Hash the supplied profile without
	// retaining arbitrary source headers or a receiving account identifier.
	settings, err := json.Marshal(profile)
	if err != nil {
		return result, err
	}
	result.ProfileSHA256 = fmt.Sprintf("%x", sha256.Sum256(settings))
	result.NormalizationVersion = NormalizationVersion
	return result, nil
}

func header(s string) string {
	s = strings.TrimPrefix(strings.TrimSpace(s), "\ufeff")
	return strings.ToLower(s)
}

func validateHeaders(p Profile, available map[string]int) string {
	required := map[string][]string{
		"stripe_itemized":  {"balance_transaction_id", "reporting_category", "currency", "gross", "fee", "net", "automatic_payout_id"},
		"stripe_balance":   {"balance_transaction_id", "reporting_category", "currency", "gross", "fee", "net"},
		"bank_csv":         {"posting_date", "currency"},
		"ledger_csv":       {"journal_id", "posting_id", "account", "timestamp", "external_reference", "amount", "currency", "side"},
		"payout_control":   {"payout_id", "arrival_date", "currency", "amount"},
		"adyen_settlement": {"Merchant Account", "Creation Date", "Type", "Net Currency", "Net Debit (NC)", "Net Credit (NC)", "Batch Number", "Modification Reference"},
	}
	has := func(key string) bool {
		if alias := p.Columns[key]; alias != "" {
			key = alias
		}
		_, ok := available[header(key)]
		return ok
	}
	for _, key := range required[p.Format] {
		if !has(key) {
			return key
		}
	}
	if (p.Format == "stripe_itemized" || p.Format == "stripe_balance") && !has("created_utc") && (!has("created") || p.TimeZone == "") {
		return "created_utc or created with an explicit report time zone"
	}
	if p.Format == "bank_csv" && !has("amount") && (!has("credit") || !has("debit")) {
		return "amount or both debit and credit"
	}
	return ""
}

func (r *Result) add(row int, code, message string) {
	if len(r.Diagnostics) < MaxDiagnostics {
		r.Diagnostics = append(r.Diagnostics, Diagnostic{row, code, message})
	}
}

func Ref(value string) string {
	if referencePattern.MatchString(value) {
		return value
	}
	return ""
}

func categoryName(value string) string {
	if value := Ref(value); value != "" {
		return value
	}
	return "unrecognized"
}

func stamp(value, layout string, loc *time.Location) (time.Time, error) {
	layouts := []string{time.RFC3339Nano, "2006-01-02 15:04:05", "2006-01-02"}
	if layout != "" {
		layouts = []string{layout}
	}
	for _, option := range layouts {
		if parsed, err := time.ParseInLocation(option, value, loc); err == nil && parsed.Year() >= 1900 && parsed.Year() <= 9999 {
			return parsed.UTC(), nil
		}
	}
	return time.Time{}, errors.New("invalid timestamp")
}

func parseRow(p Profile, loc *time.Location, get func(string) string) (e domain.Evidence, err error) {
	e.Currency = strings.ToUpper(get("currency"))
	switch p.Format {
	case "stripe_itemized", "stripe_balance":
		return stripe(p, loc, get, e)
	case "adyen_settlement":
		return adyen(p, loc, get)
	case "ledger_csv":
		e.SourceID, e.Journal, e.LedgerAccount = Ref(get("posting_id")), Ref(get("journal_id")), Ref(get("account"))
		e.Reference, e.Direction = Ref(get("external_reference")), strings.ToLower(get("side"))
		if e.SourceID == "" || e.Journal == "" || e.LedgerAccount == "" {
			return e, errors.New("missing or unsafe ledger identifier")
		}
		if e.Direction != "debit" && e.Direction != "credit" {
			return e, errors.New("ledger side must be debit or credit")
		}
		e.Category = "ledger_posting"
		e.Effective, err = stamp(get("timestamp"), p.DateLayout, loc)
		if err != nil {
			return e, err
		}
		e.Net, err = money.Parse(e.Currency, get("amount"))
		if err != nil || e.Net <= 0 {
			return e, errors.New("invalid unsigned ledger amount")
		}
		if e.Direction == "credit" {
			e.Net = -e.Net
		}
	case "bank_csv":
		e.SourceID, e.Reference = Ref(get("transaction_id")), Ref(get("reference"))
		if get("transaction_id") != "" && e.SourceID == "" {
			return e, errors.New("invalid bank transaction identifier")
		}
		e.Effective, err = stamp(get("posting_date"), p.DateLayout, loc)
		if err != nil {
			return e, err
		}
		if value := get("value_date"); value != "" {
			date, err := stamp(value, p.DateLayout, loc)
			if err != nil {
				return e, err
			}
			e.ValueDate = &date
		}
		if get("amount") != "" {
			if get("debit") != "" || get("credit") != "" {
				return e, errors.New("choose signed amount or debit and credit")
			}
			e.Net, err = money.Parse(e.Currency, get("amount"))
		} else {
			e.Net, err = directional(e.Currency, get("credit"), get("debit"))
		}
		if err != nil || e.Net == 0 {
			return e, errors.New("invalid bank amount")
		}
		e.Category = bankCategory(e.Net)
		if get("entry_type") == "fee" {
			e.Category = "bank_fee"
		}
	case "payout_control":
		e.SourceID, e.Payout, e.Reference = Ref(get("payout_id")), Ref(get("payout_id")), Ref(get("bank_reference"))
		if e.SourceID == "" {
			return e, errors.New("invalid payout identifier")
		}
		e.Effective, err = stamp(get("arrival_date"), p.DateLayout, loc)
		if err != nil {
			return e, err
		}
		e.Net, err = money.Parse(e.Currency, get("amount"))
		if err != nil || e.Net <= 0 {
			return e, errors.New("invalid payout amount")
		}
		e.Category = "payout_initiated"
		if count := get("item_count"); count != "" {
			e.ControlCount, err = strconv.Atoi(count)
			if err != nil || e.ControlCount < 1 || e.ControlCount > 1000000 {
				return e, errors.New("invalid independent item count")
			}
			e.ControlRef = Ref(get("control_reference"))
			if e.ControlRef == "" {
				return e, errors.New("item count requires independent control reference")
			}
		}
	}
	e.Gross = e.Net
	return e, err
}

func bankCategory(units int64) string {
	if units < 0 {
		return "bank_debit"
	}
	return "bank_credit"
}

func directional(currency, credit, debit string) (int64, error) {
	read := func(s string) (int64, error) {
		if s == "" {
			return 0, nil
		}
		units, err := money.Parse(currency, s)
		if units < 0 {
			return 0, errors.New("debit or credit must be unsigned")
		}
		return units, err
	}
	c, err := read(credit)
	if err != nil {
		return 0, err
	}
	d, err := read(debit)
	if err != nil {
		return 0, err
	}
	if c != 0 && d != 0 {
		return 0, errors.New("debit and credit cannot both be nonzero")
	}
	return c - d, nil
}

var stripeCategories = map[string]string{
	"charge": "charge_captured", "refund": "refund_issued", "refund_failure": "refund_reversed",
	"partial_capture_reversal": "refund_issued", "dispute": "dispute_withdrawn", "dispute_reversal": "dispute_reversed",
	"dispute_fee": "dispute_fee", "fee": "processing_fee", "stripe_fee": "processing_fee", "platform_earning": "processor_adjustment",
	"adjustment": "processor_adjustment", "additional_network_cost": "processing_fee", "tax_fee": "processing_fee",
	"payout": "payout_initiated", "payout_failure": "payout_failed", "payout_reversal": "payout_reversed",
}

func stripe(p Profile, loc *time.Location, get func(string) string, e domain.Evidence) (domain.Evidence, error) {
	e.SourceID = Ref(get("balance_transaction_id"))
	if e.SourceID == "" {
		return e, errors.New("invalid balance transaction identifier")
	}
	e.Reference, e.Related, e.Payout = Ref(get("source_id")), Ref(get("charge_id")), Ref(get("automatic_payout_id"))
	if e.Reference == "" {
		e.Reference = e.Related
	}
	if v := Ref(get("order_id")); v != "" && e.Related == "" {
		e.Related = v
	}
	e.SourceCategory = categoryName(get("reporting_category"))

	e.Category = stripeCategories[e.SourceCategory]
	if e.Category == "" {
		e.Category = "unsupported"
	}
	var err error
	if createdUTC := get("created_utc"); createdUTC != "" {
		e.Effective, err = stamp(createdUTC, p.DateLayout, time.UTC)
	} else if p.TimeZone != "" {
		e.Effective, err = stamp(get("created"), p.DateLayout, loc)
	} else {
		return e, errors.New("Stripe created timestamp requires an explicit report time zone")
	}
	if err != nil {
		return e, err
	}
	if available := get("available_on_utc"); available != "" {
		date, err := stamp(available, "", time.UTC)
		if err != nil {
			return e, err
		}
		e.Available = &date
	}
	e.Gross, err = money.Parse(e.Currency, get("gross"))
	if err != nil {
		return e, err
	}
	e.Fee, err = money.Parse(e.Currency, get("fee"))
	if err != nil {
		return e, err
	}
	e.Net, err = money.Parse(e.Currency, get("net"))
	if err != nil {
		return e, err
	}
	net, err := money.Sub(e.Gross, e.Fee)
	if err != nil || net != e.Net {
		return e, errors.New("Stripe gross minus fee does not equal net")
	}
	switch e.Category {
	case "payout_initiated", "payout_failed", "payout_reversed":
		if e.Reference == "" {
			return e, errors.New("payout movement requires a source identifier")
		}
		e.Payout = e.Reference
		if trace := Ref(get("payout_reference_token")); trace != "" {
			e.Reference = trace
		}
		if e.Category == "payout_initiated" {
			if e.Net >= 0 || e.Fee != 0 {
				return e, errors.New("payout movement must be a negative balance debit without fee")
			}
			e.Net, err = money.Sub(0, e.Net)
			if err != nil {
				return e, err
			}
		}
	}
	return e, nil
}

func adyen(p Profile, loc *time.Location, get func(string) string) (e domain.Evidence, err error) {
	merchant := Ref(get("Merchant Account"))
	if merchant == "" || p.AccountRef == "" || merchant != p.AccountRef {
		return e, errors.New("Adyen row is outside the configured merchant")
	}
	if p.TimeZone == "" {
		return e, errors.New("Adyen reports require an explicit report time zone")
	}
	e.Currency = strings.ToUpper(get("Net Currency"))
	e.SourceCategory = categoryName(get("Type"))
	e.Payout = Ref(get("Batch Number"))
	if e.Payout == "" {
		return e, errors.New("missing settlement batch number")
	}
	e.Effective, err = stamp(get("Creation Date"), p.DateLayout, loc)
	if err != nil {
		return e, err
	}
	e.Net, err = directional(e.Currency, get("Net Credit (NC)"), get("Net Debit (NC)"))
	if err != nil {
		return e, err
	}
	types := map[string]string{"Settled": "charge_captured", "Refunded": "refund_issued", "RefundedReversed": "refund_reversed",
		"Chargeback": "dispute_withdrawn", "SecondChargeback": "dispute_withdrawn", "ChargebackReversed": "dispute_reversed",
		"MerchantPayout": "payout_initiated", "Fee": "processing_fee", "InvoiceDeduction": "processor_adjustment", "ReserveAdjustment": "processor_adjustment"}
	e.Category = types[e.SourceCategory]
	if e.Category == "" {
		e.Category = "unsupported"
	}
	if gross := strings.ToUpper(get("Gross Currency")); gross != "" && gross != e.Currency {
		e.Category = "unsupported"
	}
	psp, modification := Ref(get("PSP Reference")), Ref(get("Modification Reference"))
	e.Reference, e.Related = psp, Ref(get("Merchant Reference"))
	if e.Category == "payout_initiated" {
		e.Reference = txPattern.FindString(get("Modification Reference"))
		if e.Reference == "" || e.Net >= 0 {
			return e, errors.New("invalid Adyen payout debit or payout reference")
		}
		e.SourceID = e.Reference
		e.Net, err = money.Sub(0, e.Net)
		if err != nil {
			return e, err
		}
	} else if modification != "" || psp != "" {
		sum := sha256.Sum256([]byte(strings.Join([]string{e.Payout, e.SourceCategory, psp, modification}, "\x00")))
		e.SourceID = hex.EncodeToString(sum[:])
	}
	if e.Category == "charge_captured" || e.Category == "refund_issued" || e.Category == "refund_reversed" || strings.HasPrefix(e.Category, "dispute_") {
		if get("Gross Credit (GC)") == "" && get("Gross Debit (GC)") == "" {
			return e, errors.New("payment-level entry requires gross debit or credit")
		}
		e.Gross, err = directional(e.Currency, get("Gross Credit (GC)"), get("Gross Debit (GC)"))
		if err != nil {
			return e, err
		}
		e.Fee, err = money.Sub(e.Gross, e.Net)
		if err != nil {
			return e, err
		}
	}
	return e, nil
}

func Fingerprint(e domain.Evidence) (string, error) {
	e.ID, e.AccountID, e.ImportID, e.Row, e.Sequence = 0, 0, 0, 0, 0
	e.Ingested = time.Time{}
	e.Format = ""
	body, err := json.Marshal(e)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:]), nil
}
