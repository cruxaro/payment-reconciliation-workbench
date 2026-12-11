package ingestion

import (
	"github.com/orivstelq/payment-reconciliation-workbench/internal/domain"
	"strings"
	"testing"
)

func TestProfileProvenance(t *testing.T) {
	parse := func(p Profile) Result {
		t.Helper()
		r, err := Parse(strings.NewReader("when,money,currency\n2026-01-01,10.00,USD\n"), p, 1, func(domain.Evidence) error { return nil })
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	a := parse(Profile{Format: "bank_csv", Columns: map[string]string{"posting_date": "when", "amount": "money"}})
	b := parse(Profile{Format: "bank_csv", Columns: map[string]string{"amount": "money", "posting_date": "when"}})
	c := parse(Profile{Format: "bank_csv", TimeZone: "UTC", Columns: map[string]string{"amount": "money", "posting_date": "when"}})
	if a.NormalizationVersion != 2 || len(a.ProfileSHA256) != 64 || a.ProfileSHA256 != b.ProfileSHA256 || a.ProfileSHA256 == c.ProfileSHA256 || a.Digest != c.Digest {
		t.Fatal("invalid import provenance")
	}
}
