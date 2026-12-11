package ingestion

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/orivstelq/payment-reconciliation-workbench/internal/domain"
)

func TestBankMappingAndIdenticalLegitimateRecords(t *testing.T) {
	p := Profile{Format: "bank_csv", DateLayout: "01/02/2006", Columns: map[string]string{"posting_date": "Date", "currency": "CCY", "debit": "Out", "credit": "In"}}
	var records []domain.Evidence
	result, err := Parse(strings.NewReader("Date,CCY,In,Out,Description\n01/07/2026,USD,18.00,,unneeded name\n01/07/2026,USD,18.00,,unneeded name\n"), p, 10, func(e domain.Evidence) error {
		records = append(records, e)
		return nil
	})
	if err != nil || result.Accepted != 2 || records[0].SourceID != "" || records[1].Net != 1800 {
		t.Fatal(result, err)
	}
}

func TestBankFeeCreditsAndDebitsRemainSeparateEvidence(t *testing.T) {
	input := "transaction_id,posting_date,currency,amount,entry_type\n" +
		"fee-debit,2026-01-07,USD,-1.10,fee\nfee-credit,2026-01-08,USD,0.10,fee\n"
	result, err := Parse(strings.NewReader(input), Profile{Format: "bank_csv"}, 2, func(domain.Evidence) error { return nil })
	if err != nil || result.Accepted != 2 || result.Sample[0].Category != "bank_fee" || result.Sample[1].Category != "bank_fee" ||
		result.Sample[0].Net != -110 || result.Sample[1].Net != 10 {
		t.Fatal(result, err)
	}
}

func TestStripeUnknownAndInconsistentRows(t *testing.T) {
	input := "balance_transaction_id,source_id,reporting_category,currency,gross,fee,net,created_utc\n" +
		"txn_1,ch_1,unknown,USD,12.00,1.00,11.00,2026-01-03\n" +
		"txn_2,ch_2,charge,USD,12.00,1.00,10.99,2026-01-03\n"
	result, err := Parse(strings.NewReader(input), Profile{Format: "stripe_balance"}, 20, func(e domain.Evidence) error { return nil })
	if err != nil || result.Quarantined != 1 || result.Errors != 1 || result.Sample[0].Payout != "" {
		t.Fatal(result, err)
	}
}

func TestAdyenPayoutReference(t *testing.T) {
	input := "Merchant Account,Creation Date,Type,Net Currency,Net Debit (NC),Net Credit (NC),Batch Number,Modification Reference\n" +
		"storeA,2026-01-05 12:00:00,MerchantPayout,EUR,104.25,,2,\"TX4313726XT batch 2, storeA\"\n"
	result, err := Parse(strings.NewReader(input), Profile{Format: "adyen_settlement", AccountRef: "storeA", TimeZone: "Europe/Amsterdam"}, 20, func(e domain.Evidence) error { return nil })
	if err != nil || result.Accepted != 1 || result.Sample[0].Net != 10425 || result.Sample[0].Reference != "TX4313726XT" {
		t.Fatal(result, err)
	}
}

func TestCAMTAccountAndXMLLimits(t *testing.T) {
	input := `<Document xmlns="` + camtNamespace + `"><BkToCstmrStmt><Stmt><Acct><Id><Othr><Id>acct1</Id></Othr></Id></Acct>
 <Ntry><Amt Ccy="EUR">42.52</Amt><CdtDbtInd>DBIT</CdtDbtInd><Sts><Cd>BOOK</Cd></Sts>
 <BookgDt><Dt>2026-01-04</Dt></BookgDt><AcctSvcrRef>bank1</AcctSvcrRef></Ntry></Stmt></BkToCstmrStmt></Document>`
	p := Profile{Format: "camt053", AccountRef: "acct1"}
	nop := func(e domain.Evidence) error { return nil }
	result, err := Parse(strings.NewReader(input), p, 20, nop)
	if err != nil || result.Accepted != 1 || result.Sample[0].Net != -4252 {
		t.Fatal(result, err)
	}
	p.AccountRef = "acct2"
	if _, err := Parse(strings.NewReader(input), p, 20, nop); err == nil {
		t.Fatal("wrong account accepted")
	}
	if _, err := Parse(strings.NewReader(`<!DOCTYPE Document>`+input), p, 20, nop); err == nil {
		t.Fatal("directive allowed")
	}
	deep := strings.Replace(input, "<Ntry>", strings.Repeat("<nested>", 40)+strings.Repeat("</nested>", 40)+"<Ntry>", 1)
	if _, err := Parse(strings.NewReader(deep), p, 20, nop); err == nil {
		t.Fatal("excessive depth allowed")
	}
}

func TestCAMTBookedBalanceControl(t *testing.T) {
	const balanceTemplate = `<Bal><Tp><CdOrPrtry><Cd>%s</Cd></CdOrPrtry></Tp><Amt Ccy="EUR">%s</Amt><CdtDbtInd>%s</CdtDbtInd><Dt><Dt>%s</Dt></Dt></Bal>`
	const entries = `<Ntry><Amt Ccy="EUR">110.00</Amt><CdtDbtInd>CRDT</CdtDbtInd><Sts><Cd>BOOK</Cd></Sts>
 <BookgDt><Dt>2026-01-04</Dt></BookgDt><AcctSvcrRef>bank1</AcctSvcrRef></Ntry>
 <Ntry><Amt Ccy="EUR">42.52</Amt><CdtDbtInd>DBIT</CdtDbtInd><Sts><Cd>BOOK</Cd></Sts>
 <BookgDt><Dt>2026-01-05</Dt></BookgDt><AcctSvcrRef>bank2</AcctSvcrRef></Ntry>`
	opening := fmt.Sprintf(balanceTemplate, "OPBD", "50.00", "DBIT", "2026-01-03")
	closing := fmt.Sprintf(balanceTemplate, "CLBD", "17.48", "CRDT", "2026-01-05")
	const partial = `<StmtPgntn><PgNb>1</PgNb><LastPgInd>false</LastPgInd></StmtPgntn>`
	for _, tc := range []struct {
		name, body, status, difference string
	}{
		{"valid negative opening and mixed directions", opening + closing + entries, "verified", "0"},
		{"one cent shortage", opening + strings.Replace(closing, "17.48", "17.47", 1) + entries, "mismatch", "-1"},
		{"partial page", partial + opening + closing + entries, "unverified", ""},
		{"single control", opening + entries, "unverified", ""},
		{"no controls", entries, "missing", ""},
		{"duplicate entry identifier", opening + closing + strings.ReplaceAll(entries, "bank2", "bank1"), "unverified", ""},
		{"mixed currencies", opening + closing + strings.Replace(entries, "EUR", "USD", 1), "unverified", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := `<Document xmlns="` + camtNamespace + `"><BkToCstmrStmt><Stmt><Acct><Id><Othr><Id>acct1</Id></Othr></Id></Acct>` + tc.body + `</Stmt></BkToCstmrStmt></Document>`
			result, err := Parse(strings.NewReader(source), Profile{Format: "camt053", AccountRef: "acct1"}, 10, func(domain.Evidence) error { return nil })
			if err != nil || result.Accepted != 2 || len(result.BalanceChecks) != 1 {
				t.Fatal(result, err)
			}
			check := result.BalanceChecks[0]
			if check.Statement != 1 || check.Status != tc.status || check.Difference != tc.difference {
				t.Fatal(check)
			}
			if tc.difference != "" && (check.Opening != "-5000" || check.Movement != "6748" || check.Currency != "EUR") {
				t.Fatal(check)
			}
		})
	}
}

func FuzzBank(f *testing.F) {
	f.Add([]byte("posting_date,currency,amount\n2026-01-05,JPY,50\n"))
	f.Add([]byte("posting_date,currency,amount\n2026-01-05,USD,\""))
	f.Fuzz(func(t *testing.T, data []byte) {
		reader := io.LimitReader(bytes.NewReader(data), 65536)
		_, _ = Parse(reader, Profile{Format: "bank_csv"}, 1000, func(e domain.Evidence) error { return nil })
	})
}

func BenchmarkBankParsing(b *testing.B) {
	for _, size := range []int{10000, 100000, 1000000} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			data := []byte("posting_date,currency,amount\n" + strings.Repeat("2026-01-05,USD,32.40\n", size))
			b.SetBytes(int64(len(data)))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				report, err := Parse(bytes.NewReader(data), Profile{Format: "bank_csv"}, size, func(e domain.Evidence) error { return nil })
				if err != nil || report.Accepted != size {
					b.Fatal(report.Accepted, err)
				}
			}
		})
	}
}
