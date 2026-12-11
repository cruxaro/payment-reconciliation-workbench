package reconciliation

import (
	"context"
	"fmt"
	"math"
	"math/big"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/orivstelq/payment-reconciliation-workbench/internal/domain"
)

var instant = time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
var rules = domain.Rule{ID: 1, WindowDays: 5, MaxPool: 60, MaxSubset: 8, Budget: 40000}
var relation = domain.Relationship{ID: 1, LeftID: 1, RightID: 2, Kind: domain.PayoutBank, Currency: "USD"}

func evidence(id, account, amount int64, category, reference string) Item {
	return Item{domain.Evidence{ID: id, AccountID: account, Currency: "USD", Effective: instant, Category: category, Reference: reference, Net: amount, Gross: amount}, amount}
}

func TestSignedSplitAndIsolation(t *testing.T) {
	values := []Item{evidence(1, 1, 100, "payout_initiated", "po_a"), evidence(2, 2, 125, "bank_credit", "po_a"), evidence(3, 2, -25, "bank_debit", "po_a"),
		evidence(4, 3, 100, "bank_credit", "po_a"), evidence(5, 2, 100, "bank_credit", "po_a")}
	values[4].Evidence.Currency = "EUR"
	result := Run(t.Context(), relation, rules, values, time.Time{}, time.Time{})
	if len(result.Matches) != 1 || len(result.Matches[0].Legs) != 3 {
		t.Fatalf("%+v", result)
	}
	if result.Matches[0].Trace.Provenance != "inferred_reference_allocation" {
		t.Fatal(result.Matches[0].Trace)
	}
	slices.Reverse(values)
	again := Run(t.Context(), relation, rules, values, time.Time{}, time.Time{})
	if !reflect.DeepEqual(result, again) {
		t.Fatal("reordered equivalent inputs changed deterministic decisions")
	}
}

func TestAmbiguityAndBudget(t *testing.T) {
	values := []Item{evidence(1, 1, 100, "payout_initiated", ""), evidence(2, 2, 100, "bank_credit", ""), evidence(3, 2, 100, "bank_credit", "")}
	result := Run(t.Context(), relation, rules, values, time.Time{}, time.Time{})
	if len(result.Matches) != 0 || len(result.Findings) != 3 || result.Findings[0].Kind != "overlapping_candidates" {
		t.Fatalf("%+v", result)
	}
	limited := rules
	limited.Budget = 10
	for i := int64(4); i < 25; i++ {
		values = append(values, evidence(i, 2, 25, "bank_credit", ""))
	}
	limitedResult := Run(t.Context(), relation, limited, values, time.Time{}, time.Time{})
	if len(limitedResult.Matches) != 0 || len(limitedResult.Findings) != len(values) || !limitedResult.Findings[0].Trace.Incomplete {
		t.Fatalf("%+v", limitedResult)
	}
}

func TestReferenceOverflowReportsBothSidesAtPeriodBoundary(t *testing.T) {
	left := evidence(1, 1, 100, "payout_initiated", "same")
	left.Evidence.Effective = instant.AddDate(0, 0, -1)
	values := []Item{left, evidence(2, 2, 100, "bank_credit", "same"),
		evidence(3, 2, 100, "bank_credit", "same"), evidence(4, 2, 100, "bank_credit", "same"),
		evidence(5, 2, 50, "bank_credit", "other")}
	rule := rules
	rule.MaxPool = 2
	for _, from := range []time.Time{instant, left.Evidence.Effective} {
		result := Run(t.Context(), relation, rule, values, from, instant.AddDate(0, 0, 1))
		want := len(values)
		if from.Equal(instant) {
			want--
		}
		if len(result.Matches) != 0 || len(result.Findings) != want {
			t.Fatal(result)
		}
		for i, finding := range result.Findings {
			if finding.Kind != "candidate_pool_exceeded" || !finding.Trace.Incomplete || finding.EvidenceID != int64(len(values)-want+i+1) {
				t.Fatal(finding)
			}
		}
	}
}

func TestSubsetRejectsCompetingExplicitReferences(t *testing.T) {
	payout := evidence(1, 1, 100, "payout_initiated", "payout-1")
	bank := evidence(2, 2, 100, "bank_credit", "other-2")
	result := Run(t.Context(), relation, rules, []Item{payout, bank}, time.Time{}, time.Time{})
	if len(result.Matches) != 0 || len(result.Findings) != 2 {
		t.Fatal(result)
	}
	for _, finding := range result.Findings {
		if finding.Kind != "conflicting_reference" || !slices.Equal(finding.Trace.EvidenceIDs, []int64{1, 2}) {
			t.Fatal(finding)
		}
	}
	bank.Evidence.Reference = ""
	result = Run(t.Context(), relation, rules, []Item{payout, bank}, time.Time{}, time.Time{})
	if len(result.Matches) != 1 || result.Matches[0].Trace.Provenance != "mathematically_inferred" {
		t.Fatal(result)
	}
}

func TestPayoutTotalDoesNotAttestCoverage(t *testing.T) {
	rel := domain.Relationship{LeftID: 1, RightID: 1, Kind: domain.ActivityPayout, Currency: "USD"}
	charge, payout := evidence(1, 1, 100, "charge_captured", ""), evidence(2, 1, 100, "payout_initiated", "")
	charge.Evidence.Payout, payout.Evidence.Payout = "po_a", "po_a"
	input := []Item{charge, payout}
	result := Run(t.Context(), rel, rules, input, time.Time{}, time.Time{})
	if len(result.Matches) != 0 || len(result.Findings) != 2 {
		t.Fatalf("%+v", result)
	}
	input[1].Evidence.ControlCount = 1
	input[1].Evidence.ControlRef = "report_control"
	result = Run(t.Context(), rel, rules, input, time.Time{}, time.Time{})
	if len(result.Matches) != 1 || len(result.Findings) != 0 {
		t.Fatalf("%+v", result)
	}
}

func TestPayoutLifecycleReview(t *testing.T) {
	payout := evidence(1, 1, 100, "payout_initiated", "settlement")
	payout.Evidence.Payout = "po_a"
	payout.Remaining = 0 // The processor's status changed after this was matched.
	failure := evidence(2, 1, 100, "payout_failed", "po_a")
	failure.Evidence.Payout = "po_a"
	failure.Evidence.Effective = instant.AddDate(0, 1, 0)
	unlinked := evidence(3, 1, 80, "payout_initiated", "other")
	bank := evidence(4, 2, 80, "bank_credit", "other")
	quarantined := evidence(5, 1, 100, "payout_reversed", "po_a")
	quarantined.Evidence.Payout = "po_a"
	quarantined.Evidence.Sequence = 10
	quarantined.Evidence.Quarantined = true
	unidentified := evidence(6, 1, 60, "payout_failed", "")
	values := []Item{payout, failure, unlinked, bank, quarantined, unidentified}
	result := Run(t.Context(), relation, rules, values, instant, instant.AddDate(0, 0, 1))
	if len(result.Matches) != 1 || len(result.Findings) != 2 {
		t.Fatalf("unexpected lifecycle decisions: %+v", result)
	}
	first := result.Findings[0]
	if first.EvidenceID != 1 || first.Kind != "payout_failed" || !slices.Equal(first.Trace.ControlIDs, []int64{2}) {
		t.Fatalf("expected the previously matched payout to be linked to its failure: %+v", first)
	}
	if next := result.Findings[1]; next.EvidenceID != 6 || next.Trace.LeftAmount != "60" {
		t.Fatalf("expected the unlinked status to retain its independent amount: %+v", next)
	}
	slices.Reverse(values)
	if again := Run(t.Context(), relation, rules, values, instant, instant.AddDate(0, 0, 1)); !reflect.DeepEqual(result, again) {
		t.Fatalf("lifecycle decisions changed under input reordering: %+v", again)
	}
}

func TestFailedSettlementDoesNotInvalidateLedgerActivity(t *testing.T) {
	rel := domain.Relationship{LeftID: 2, RightID: 1, Kind: domain.LedgerActivity, Currency: "USD"}
	posted := evidence(1, 2, 100, "ledger_posting", "charge-a")
	charge := evidence(2, 1, 100, "charge_captured", "charge-a")
	failure := evidence(3, 1, 100, "payout_failed", "payout-a")
	charge.Evidence.Payout, failure.Evidence.Payout = "payout-a", "payout-a"
	result := Run(t.Context(), rel, rules, []Item{posted, charge, failure}, time.Time{}, time.Time{})
	if len(result.Matches) != 1 || len(result.Findings) != 0 {
		t.Fatal(result)
	}
}

func TestSeparatelyBookedBankFeesRemainUnallocated(t *testing.T) {
	values := []Item{evidence(1, 1, 100, "payout_initiated", "settlement"),
		evidence(2, 2, 100, "bank_credit", "settlement"), evidence(3, 2, -10, "bank_fee", "settlement"),
		evidence(4, 2, 8, "bank_fee", "credit-1")}
	result := Run(t.Context(), relation, rules, values, time.Time{}, time.Time{})
	if len(result.Matches) != 1 || len(result.Matches[0].Legs) != 2 || len(result.Findings) != 2 {
		t.Fatal(result)
	}
	for i, finding := range result.Findings {
		if finding.Kind != "bank_fee_unresolved" || finding.EvidenceID != int64(i+3) || finding.Trace.RightAmount != fmt.Sprint(values[i+2].Evidence.Net) {
			t.Fatal(finding)
		}
	}
	if len(result.Balances) != 3 || result.Balances[1].UnresolvedUnits != "8" || result.Balances[2].UnresolvedUnits != "-10" {
		t.Fatal(result.Balances)
	}
}

func TestRunBalancesKeepUnresolvedAmountsBySign(t *testing.T) {
	partial := evidence(1, 1, 150, "payout_initiated", "partly-paid")
	partial.Remaining = 100
	values := []Item{
		partial,
		evidence(2, 2, 100, "bank_credit", "partly-paid"),
		evidence(3, 2, -40, "bank_debit", "unexplained-debit"),
		evidence(4, 1, math.MaxInt64, "payout_initiated", "large-payout-a"),
		evidence(5, 1, math.MaxInt64, "payout_initiated", "large-payout-b"),
	}
	result := Run(t.Context(), relation, rules, values, time.Time{}, time.Time{})
	if len(result.Matches) != 1 || result.Currency != "USD" {
		t.Fatal(result)
	}
	want := []Balance{
		{Side: "left", Sign: "positive", SourceUnits: "18446744073709551764", PriorUnits: "50", NewUnits: "100", UnresolvedUnits: "18446744073709551614", UnresolvedEvidence: 2},
		{Side: "right", Sign: "positive", SourceUnits: "100", PriorUnits: "0", NewUnits: "100", UnresolvedUnits: "0"},
		{Side: "right", Sign: "negative", SourceUnits: "-40", PriorUnits: "0", NewUnits: "0", UnresolvedUnits: "-40", UnresolvedEvidence: 1},
	}
	if !slices.Equal(want, result.Balances) {
		t.Fatalf("got %+v, want %+v", result.Balances, want)
	}
}

func TestBusinessDayWindowCrossesWeekendAndHoliday(t *testing.T) {
	friday := time.Date(2026, 2, 13, 12, 0, 0, 0, time.UTC)
	payout := evidence(1, 1, 100, "payout_initiated", "weekend")
	payout.Evidence.Effective = friday
	bank := evidence(2, 2, 100, "bank_credit", "weekend")
	bank.Evidence.Effective = friday.AddDate(0, 0, 4)
	calendarRule := rules
	calendarRule.WindowDays = 1
	input := []Item{payout, bank}
	if result := Run(t.Context(), relation, calendarRule, input, time.Time{}, time.Time{}); len(result.Matches) != 0 {
		t.Fatal(result)
	}
	calendarRule.BusinessDays = true
	if result := Run(t.Context(), relation, calendarRule, input, time.Time{}, time.Time{}); len(result.Matches) != 0 {
		t.Fatal(result)
	}
	calendarRule.Holidays = []string{"2026-02-16"}
	result := Run(t.Context(), relation, calendarRule, input, time.Time{}, time.Time{})
	if len(result.Matches) != 1 || len(result.Findings) != 0 {
		t.Fatal(result)
	}
	trace := result.Matches[0].Trace
	if trace.DayBasis != "business_days" || trace.DateDifferenceDays == nil || *trace.DateDifferenceDays != 1 {
		t.Fatal(trace)
	}
}

func TestBusinessCalendarAgainstDailyCount(t *testing.T) {
	calendarRule := rules
	calendarRule.BusinessDays = true
	calendarRule.Holidays = []string{"1970-01-05", "1969-12-30"}
	calendar := newCalendar(calendarRule)
	epoch := time.Unix(0, 0).UTC()
	for i := -14; i < 14; i++ {
		start := epoch.AddDate(0, 0, i)
		want := int64(0)
		for j := 1; j <= 21; j++ {
			end := start.AddDate(0, 0, j)
			if end.Weekday() != time.Saturday && end.Weekday() != time.Sunday && !slices.Contains(calendarRule.Holidays, end.Format(time.DateOnly)) {
				want++
			}
			if got := calendar.ordinal(end) - calendar.ordinal(start); got != want {
				t.Fatalf("%s to %s: got %d want %d", start, end, got, want)
			}
			calendarRule.WindowDays = int(want)
			if end.Sub(start) > SearchWindow(calendarRule) {
				t.Fatalf("search window excluded %s to %s", start, end)
			}
		}
	}
}

func TestCompareOutcomesIdentifiesAllocationGroupAndFindingChanges(t *testing.T) {
	legs := []domain.Leg{{EvidenceID: 1, Side: "left", Units: 100}, {EvidenceID: 2, Side: "right", Units: 100}}
	baseline := Result{Matches: []domain.Match{{Legs: legs, Trace: domain.Trace{Pass: "exact_reference", RuleID: 1}}},
		Findings: []domain.Finding{{EvidenceID: 2, Kind: "prior_finding"}}}
	ordered := Result{Matches: []domain.Match{{Legs: []domain.Leg{legs[1], legs[0]}, Trace: domain.Trace{Pass: "exact_reference", RuleID: 9}}},
		Findings: baseline.Findings}
	if diff := CompareOutcomes(baseline, ordered); diff.Total != 0 || len(diff.Items) != 0 {
		t.Fatal(diff)
	}
	reallocated := Result{Matches: []domain.Match{{Legs: []domain.Leg{legs[0], {EvidenceID: 3, Side: "right", Units: 100}},
		Trace: domain.Trace{Pass: "signed_subset"}}}, Findings: []domain.Finding{{EvidenceID: 2, Kind: "bank_movement_unresolved"}}}
	diff := CompareOutcomes(baseline, reallocated)
	if diff.Total != 3 || diff.Items[0].EvidenceID != 1 || !slices.Equal(diff.Items[0].Reasons, []string{"allocation_group_changed", "matching_pass_changed"}) ||
		diff.Items[1].EvidenceID != 2 || !slices.Equal(diff.Items[1].Reasons, []string{"allocation_removed", "findings_changed"}) ||
		diff.Items[2].EvidenceID != 3 || !slices.Equal(diff.Items[2].Reasons, []string{"allocation_added"}) {
		t.Fatal(diff)
	}
}

func TestSubsetEnumerationAgreesWithOracle(t *testing.T) {
	rng := rand.New(rand.NewPCG(42, 17))
	for trial := 0; trial < 500; trial++ {
		n := rng.IntN(9) + 1
		values := make([]Item, n)
		for i := range values {
			values[i] = evidence(int64(i+1), 2, int64(rng.IntN(140)-70), "bank_credit", "")
		}
		max := rng.IntN(5) + 1
		oracle := map[string]int{}
		for mask := 1; mask < 1<<n; mask++ {
			total := new(big.Int)
			cardinality := 0
			for i := 0; i < n; i++ {
				if mask>>i&1 != 0 {
					total.Add(total, big.NewInt(values[i].Remaining))
					cardinality++
				}
			}
			if cardinality <= max {
				oracle[total.String()]++
			}
		}
		got := map[string]int{}
		budget := 1000
		if !enumerate(values, max, &budget, func(s subset) bool { got[s.key]++; return true }) || !reflect.DeepEqual(oracle, got) {
			t.Fatalf("trial %d differs from exhaustive masks", trial)
		}
	}
}

func BenchmarkExactMatching(b *testing.B) {
	for _, size := range []int{10000, 100000, 1000000} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			input := make([]Item, 0, size)
			for i := 0; i < size/2; i++ {
				ref := fmt.Sprintf("po_%07d", i)
				input = append(input, evidence(int64(i*2+1), 1, 100, "payout_initiated", ref), evidence(int64(i*2+2), 2, 100, "bank_credit", ref))
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				got := Run(context.Background(), relation, rules, input, time.Time{}, time.Time{})
				if len(got.Matches) != size/2 {
					b.Fatal(len(got.Matches))
				}
			}
		})
	}
}

func BenchmarkGuardedSolver(b *testing.B) {
	input := []Item{evidence(1, 1, 49, "payout_initiated", "")}
	for i := int64(2); i < 61; i++ {
		input = append(input, evidence(i, 2, i%3+1, "bank_credit", ""))
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		result := Run(context.Background(), relation, rules, input, time.Time{}, time.Time{})
		if len(result.Matches) != 0 || !result.Findings[0].Trace.Incomplete {
			b.Fatal("incomplete search not identified")
		}
	}
}
