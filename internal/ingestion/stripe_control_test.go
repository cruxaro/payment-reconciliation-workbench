package ingestion

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/orivstelq/payment-reconciliation-workbench/internal/domain"
)

const summaryHeader = "currency,reporting_category,count,gross,fee,net\n"
const itemHeader = "balance_transaction_id,source_id,reporting_category,currency,gross,fee,net,created_utc,automatic_payout_id\n"
const exampleCharge = "txn_a,ch_a,charge,USD,10.00,0.30,9.70,2025-12-30,po_a\n"

func stripeItems(t *testing.T, data string, profile Profile) (Result, []domain.Evidence) {
	t.Helper()
	var items []domain.Evidence
	report, err := Parse(strings.NewReader(data), profile, maxStripeItems, func(e domain.Evidence) error {
		items = append(items, e)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return report, items
}

func TestStripeControlGroupsAndDigests(t *testing.T) {
	data := itemHeader + exampleCharge +
		"txn_b,re_b,refund,USD,-1.00,0.00,-1.00,2026-01-04,po_a\n" +
		"txn_c,ch_c,charge,JPY,150,5,145,2026-01-09,po_c\n" +
		"txn_d,po_d,payout,USD,-4.00,0.00,-4.00,2026-01-03,po_d\n"
	report, items := stripeItems(t, data, Profile{Format: "stripe_itemized"})
	summary := summaryHeader + "usd,refund,1,-1,0,-1\nUSD,charge,1,10,.30,9.70\nJPY,charge,1,150,5,145\nUSD,payout,1,-4,0,-4\n"
	summary = strings.ReplaceAll(summary, ",.30,", ",0.30,")
	check, err := CompareStripeSummary(strings.NewReader(summary), items, report, 9, "2026-01-01", "2026-02-01")
	if err != nil || check.Status != "verified" || check.AccountID != 9 || check.From != "2026-01-01" || check.To != "2026-02-01" ||
		check.SummarySHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(summary))) || check.ItemizedSHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(data))) {
		t.Fatal(check, err)
	}
	want := []struct {
		currency, category string
		totals             StripeControlTotals
	}{
		{"JPY", "charge", StripeControlTotals{1, "150", "5", "145"}},
		{"USD", "charge", StripeControlTotals{1, "1000", "30", "970"}},
		{"USD", "payout", StripeControlTotals{1, "-400", "0", "-400"}},
		{"USD", "refund", StripeControlTotals{1, "-100", "0", "-100"}},
	}
	if len(check.Groups) != len(want) {
		t.Fatal(check.Groups)
	}
	for i, w := range want {
		g := check.Groups[i]
		if g.Currency != w.currency || g.Category != w.category || !g.Match || *g.Expected != w.totals || *g.Actual != w.totals {
			t.Fatal(g)
		}
	}
	encoded, err := json.Marshal(check)
	if err != nil || !strings.Contains(string(encoded), `"Gross":"-100"`) {
		t.Fatal(string(encoded), err)
	}
}

func TestStripeControlWideSignedSums(t *testing.T) {
	for _, value := range []struct{ amount, total, minor string }{
		{"92233720368547758.07", "184467440737095516.14", "18446744073709551614"},
		{"-92233720368547758.08", "-184467440737095516.16", "-18446744073709551616"},
	} {
		data := itemHeader
		for _, id := range []string{"a", "b"} {
			data += fmt.Sprintf("txn_%s,ch_%s,adjustment,USD,%s,0,%s,2026-01-02,po_a\n", id, id, value.amount, value.amount)
		}
		report, items := stripeItems(t, data, Profile{Format: "stripe_itemized"})
		ctrl, err := CompareStripeSummary(strings.NewReader(summaryHeader+"USD,adjustment,2,"+value.total+",0,"+value.total+"\n"), items, report, 1, "2026-01-01", "2026-02-01")
		if err != nil || ctrl.Status != "verified" || ctrl.Groups[0].Actual.Net != value.minor {
			t.Fatal(ctrl, err)
		}
	}
}

func TestStripeControlMismatchesAndMissingGroups(t *testing.T) {
	report, items := stripeItems(t, itemHeader+exampleCharge, Profile{Format: "stripe_itemized"})
	for _, tc := range []struct {
		name, rows               string
		actualOnly, expectedOnly bool
	}{
		{"count", "USD,charge,2,10.00,0.30,9.70\n", false, false},
		{"same-net", "USD,charge,1,11.00,1.30,9.70\n", false, false},
		{"category", "USD,refund,1,10.00,0.30,9.70\n", true, true},
		{"cross-currency", "EUR,charge,1,10.00,0.30,9.70\n", true, true},
		{"omitted-offsetting-items", "USD,charge,2,11.00,0.30,10.70\nUSD,refund,1,-1.00,0,-1.00\n", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := CompareStripeSummary(strings.NewReader(summaryHeader+tc.rows), items, report, 3, "2026-01-01", "2026-02-01")
			if err != nil || c.Status != "mismatch" || c.Reason == "" {
				t.Fatal(c, err)
			}
			var missingActual, missingExpected bool
			for _, g := range c.Groups {
				if g.Match {
					t.Fatal(g)
				}
				missingActual = missingActual || g.Actual == nil
				missingExpected = missingExpected || g.Expected == nil
			}
			if missingActual != tc.expectedOnly || missingExpected != tc.actualOnly {
				t.Fatal(c)
			}
		})
	}
}

func TestStripeControlUnverified(t *testing.T) {
	for _, tc := range []struct{ name, rows, summary string }{
		{"duplicate", exampleCharge + exampleCharge, "USD,charge,2,20.00,0.60,19.40\n"},
		{"invalid-item", exampleCharge + "txn_bad,ch_a,charge,USD,10,2,0,2026-01-02,po_a\n", "USD,charge,1,10.00,0.30,9.70\n"},
		{"quarantined", strings.Replace(exampleCharge, ",charge,", ",new_category,", 1), "USD,new_category,1,10.00,0.30,9.70\n"},
		{"unknown-summary", exampleCharge, "USD,new_category,1,10.00,0.30,9.70\n"},
		{"missing-attribution", strings.Replace(exampleCharge, "po_a\n", "\n", 1), "USD,charge,1,10.00,0.30,9.70\n"},
		{"invalid-summary-equation", exampleCharge, "USD,charge,1,10.00,0.30,7.00\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report, items := stripeItems(t, itemHeader+tc.rows, Profile{Format: "stripe_itemized"})
			c, err := CompareStripeSummary(strings.NewReader(summaryHeader+tc.summary), items, report, 1, "2026-01-01", "2026-02-01")
			if err != nil || c.Status != "unverified" || c.Reason == "" {
				t.Fatal(c, err)
			}
		})
	}
}

func TestStripeControlMalformedOrUnbounded(t *testing.T) {
	report, items := stripeItems(t, itemHeader+exampleCharge, Profile{Format: "stripe_itemized"})
	const row = "USD,charge,1,10.00,0.30,9.70\n"
	many := new(strings.Builder)
	for i := 0; i <= maxStripeGroups; i++ {
		fmt.Fprintf(many, "USD,c%d,1,10.00,0.30,9.70\n", i)
	}
	for _, s := range []string{"", summaryHeader, summaryHeader + row + row, summaryHeader + many.String(),
		strings.Repeat("a", MaxStripeSummaryBytes+1), strings.Replace(summaryHeader, "count", "net", 1) + row,
		summaryHeader + "USD,charge,-1,10.00,0.30,9.70\n", summaryHeader + "USD,charge,9007199254740992,10.00,0.30,9.70\n",
		summaryHeader + "USD,charge,1,9999999999999999999.001,0,0\n", summaryHeader + "XXX,charge,1,10,0,10\n",
		summaryHeader + "USD,charge,1,1e5,0,100000\n"} {
		if _, err := CompareStripeSummary(strings.NewReader(s), items, report, 1, "2026-01-01", "2026-02-01"); err == nil {
			t.Fatal("accepted invalid summary")
		}
	}
	for _, dates := range [][2]string{{"2026-1-1", "2026-02-01"}, {"2026-02-30", "2026-03-01"}, {"2026-02-01", "2026-02-01"}, {"2026-03-01", "2026-02-01"}} {
		if _, err := CompareStripeSummary(strings.NewReader(summaryHeader+row), items, report, 1, dates[0], dates[1]); err == nil {
			t.Fatal(dates)
		}
	}
	for _, modify := range []func(*Result, []domain.Evidence){
		func(r *Result, _ []domain.Evidence) { r.Digest = "bad" },
		func(r *Result, _ []domain.Evidence) { r.Rows = math.MaxInt },
		func(_ *Result, e []domain.Evidence) { e[0].Format = "stripe_balance" },
		func(_ *Result, e []domain.Evidence) { e[0].AccountID = 3 },
	} {
		r, rows := report, append([]domain.Evidence(nil), items...)
		modify(&r, rows)
		if _, err := CompareStripeSummary(strings.NewReader(summaryHeader+row), rows, r, 1, "2026-01-01", "2026-02-01"); err == nil {
			t.Fatal("invalid report or scope")
		}
	}
}

func TestStripeCreationTimestampZone(t *testing.T) {
	profile := Profile{Format: "stripe_itemized", TimeZone: "America/Chicago"}
	utc := strings.Replace(exampleCharge, "2025-12-30", "2026-07-01 10:30:00", 1)
	_, items := stripeItems(t, itemHeader+utc, profile)
	want := time.Date(2026, 7, 1, 10, 30, 0, 0, time.UTC)
	if !items[0].Effective.Equal(want) {
		t.Fatal(items[0].Effective)
	}
	native := strings.Replace(itemHeader, "created_utc", "created", 1) + utc
	_, items = stripeItems(t, native, profile)
	if !items[0].Effective.Equal(want.Add(5 * time.Hour)) {
		t.Fatal(items[0].Effective)
	}
	if _, err := Parse(strings.NewReader(native), Profile{Format: "stripe_itemized"}, 10, func(domain.Evidence) error { return nil }); err == nil {
		t.Fatal("accepted local created without a report timezone")
	}
	_, items = stripeItems(t, strings.Replace(itemHeader, "created_utc", "created_utc,created", 1)+strings.Replace(utc, "2026-07-01 10:30:00", "2026-07-01 10:30:00,2026-07-01 02:00:00", 1), profile)
	if !reflect.DeepEqual(items[0].Effective, want) {
		t.Fatal(items[0].Effective)
	}
}
