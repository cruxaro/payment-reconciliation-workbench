// Package scenario generates reproducible source exports with an independent oracle.
package scenario

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/orivstelq/payment-reconciliation-workbench/internal/money"
)

type Options struct {
	Seed         uint64
	Days         int
	Transactions int
	Directory    string
}
type Totals struct {
	Currency        string
	Captures        int
	LedgerGaps      int
	Payouts         int
	MissingDeposits int
	FeeErrors       int
	Net             string
}

func Generate(options Options) error {
	if options.Days < 1 || options.Days > 366 || options.Transactions < 1 || options.Directory == "" {
		return fmt.Errorf("invalid scenario size or destination")
	}
	if options.Transactions > 20000/options.Days {
		return fmt.Errorf("scenario exceeds 20,000 captures per currency; use fewer days or captures per day")
	}
	if err := os.Mkdir(options.Directory, 0700); err != nil {
		return err
	}
	rng := rand.New(rand.NewPCG(options.Seed, 0xa8917d1))
	var expected []Totals
	for _, currency := range []string{"USD", "JPY", "KWD"} {
		totals, err := generateCurrency(options, currency, rng)
		if err != nil {
			return err
		}
		expected = append(expected, totals)
	}
	expectedBody, err := json.MarshalIndent(expected, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(options.Directory, "expected.json"), append(expectedBody, '\n'), 0600)
}

type report struct {
	file *os.File
	csv  *csv.Writer
}

func (r report) close() error {
	r.csv.Flush()
	if err := r.csv.Error(); err != nil {
		r.file.Close()
		return err
	}
	return r.file.Close()
}

func generateCurrency(opts Options, cur string, rng *rand.Rand) (Totals, error) {
	create := func(name string, head []string) (report, error) {
		file, err := os.OpenFile(filepath.Join(opts.Directory, cur+"-"+name+".csv"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return report{}, err
		}
		writer := csv.NewWriter(file)
		writer.Write(head)
		return report{file, writer}, nil
	}
	out := Totals{Currency: cur}
	inputs := []struct {
		name    string
		columns []string
	}{
		{"stripe", []string{"balance_transaction_id", "source_id", "charge_id", "reporting_category", "currency", "gross", "fee", "net", "created_utc", "available_on_utc", "automatic_payout_id"}},
		{"ledger", []string{"journal_id", "posting_id", "account", "timestamp", "external_reference", "amount", "currency", "side"}},
		{"payout", []string{"payout_id", "bank_reference", "arrival_date", "currency", "amount", "item_count", "control_reference"}},
		{"bank", []string{"transaction_id", "reference", "posting_date", "value_date", "amount", "currency"}},
	}
	var reports []report
	defer func() {
		for _, r := range reports {
			r.file.Close()
		}
	}()
	for _, input := range inputs {
		r, err := create(input.name, input.columns)
		if err != nil {
			return out, err
		}
		reports = append(reports, r)
	}
	format := func(n int64) string { return money.Format(cur, n) }
	base := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	var totalNet int64
	for day := 0; day < opts.Days; day++ {
		date := base.AddDate(0, 0, day)
		when := date.Format(time.DateOnly)
		arrive := date.AddDate(0, 0, 2)
		for arrive.Weekday() == time.Saturday || arrive.Weekday() == time.Sunday {
			arrive = arrive.AddDate(0, 0, 1)
		}
		post := arrive.Format(time.DateOnly)
		payout := fmt.Sprintf("po_%s_%04d", cur, day+1)
		batch := int64(0)
		count := 0
		for tx := 0; tx < opts.Transactions; tx++ {
			id := fmt.Sprintf("%s_%04d_%06d", cur, day+1, tx+1)
			charge := "ch_" + id
			gross := int64(1500 + rng.IntN(100000))
			fee := (gross*29+500)/1000 + 30
			if (tx+1)%113 == 0 {
				fee += 11
				out.FeeErrors++
			}
			net := gross - fee
			batch += net
			count++
			out.Captures++
			reports[0].csv.Write([]string{"txn_" + id, charge, "", "charge", cur, format(gross), format(fee), format(net), when, post, payout})
			if (tx+1)%97 == 0 {
				out.LedgerGaps++
			} else {
				reports[1].csv.Write([]string{"j_" + id, "deb_" + id, "processor_receivable", when, charge, format(gross), cur, "debit"})
				reports[1].csv.Write([]string{"j_" + id, "cred_" + id, "sales", when, "", format(gross), cur, "credit"})
			}
			if (tx+1)%53 == 0 {
				refund := gross / 3
				batch -= refund
				count++
				reports[0].csv.Write([]string{"txn_ref_" + id, "re_" + id, charge, "refund", cur, format(-refund), "0", format(-refund), when, post, payout})
				reports[1].csv.Write([]string{"jr_" + id, "credr_" + id, "processor_receivable", when, "re_" + id, format(refund), cur, "credit"})
				reports[1].csv.Write([]string{"jr_" + id, "debr_" + id, "returns", when, "", format(refund), cur, "debit"})
			}
		}
		out.Payouts++
		totalNet += batch
		reports[2].csv.Write([]string{payout, payout, post, cur, format(batch), strconv.Itoa(count), "control_" + payout})
		if (day+1)%13 == 0 {
			out.MissingDeposits++
			continue
		}
		if (day+1)%7 == 0 {
			split := batch / 3
			reports[3].csv.Write([]string{"bank_a_" + payout, payout, post, post, format(split), cur})
			reports[3].csv.Write([]string{"bank_b_" + payout, payout, post, post, format(batch - split), cur})
		} else {
			reports[3].csv.Write([]string{"bank_" + payout, payout, post, post, format(batch), cur})
		}
	}
	out.Net = format(totalNet)
	for _, r := range reports {
		if err := r.close(); err != nil {
			return out, err
		}
	}
	return out, nil
}
