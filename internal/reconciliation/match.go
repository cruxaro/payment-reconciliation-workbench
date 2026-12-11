// Package reconciliation calculates deterministic matches over immutable input snapshots.
package reconciliation

import (
	"context"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/orivstelq/payment-reconciliation-workbench/internal/domain"
)

type Item struct {
	Evidence  domain.Evidence
	Remaining int64
}

type Result struct {
	Matches  []domain.Match
	Findings []domain.Finding
	Currency string
	Balances []Balance
}

func Capacity(kind, side string, evidence domain.Evidence) (int64, bool) {
	if evidence.Quarantined {
		return 0, false
	}
	switch kind {
	case domain.LedgerActivity:
		if side == "left" && evidence.Category == "ledger_posting" {
			return evidence.Net, evidence.Net != 0
		}
		if side == "right" && (evidence.Category == "charge_captured" || evidence.Category == "refund_issued" || evidence.Category == "refund_reversed") {
			return evidence.Gross, evidence.Gross != 0
		}
	case domain.ActivityPayout:
		if side == "right" && evidence.Category == "payout_initiated" {
			return evidence.Net, evidence.Net > 0
		}
		if side == "left" && evidence.Category != "payout_initiated" && evidence.Category != "payout_reversed" && evidence.Category != "payout_failed" {
			return evidence.Net, evidence.Net != 0
		}
	case domain.PayoutBank:
		if side == "left" && evidence.Category == "payout_initiated" {
			return evidence.Net, evidence.Net > 0
		}
		if side == "right" && (evidence.Category == "bank_credit" || evidence.Category == "bank_debit") {
			return evidence.Net, evidence.Net != 0
		}
	}
	return 0, false
}

type engine struct {
	ctx           context.Context
	relationship  domain.Relationship
	rule          domain.Rule
	calendar      settlementCalendar
	result        Result
	blocked       map[int64]bool
	balances      map[balanceGroup]*balanceTotals
	after, before time.Time
}

func Run(ctx context.Context, relationship domain.Relationship, rule domain.Rule, input []Item, after, before time.Time) Result {
	e := engine{ctx: ctx, relationship: relationship, rule: rule, blocked: make(map[int64]bool),
		balances: make(map[balanceGroup]*balanceTotals, 4), after: after, before: before}
	e.result.Matches, e.result.Findings = []domain.Match{}, []domain.Finding{}
	e.result.Currency = relationship.Currency
	if !rule.Valid() {
		return e.result
	}
	e.calendar = newCalendar(rule)
	settlement := relationship.Kind == domain.ActivityPayout || relationship.Kind == domain.PayoutBank
	left, right := make([]Item, 0), make([]Item, 0)
	terminalPayout := make(map[string]domain.Evidence)
	omittedPayout := make(map[string]bool)
	for _, item := range input {
		row := item.Evidence
		if row.Currency != relationship.Currency {
			continue
		}
		if settlement && !row.Quarantined && row.Payout != "" && isTerminalPayout(row.Category) {
			key := payoutKey(row)
			if prior := terminalPayout[key]; row.Sequence > prior.Sequence || (row.Sequence == prior.Sequence && row.ID > prior.ID) {
				terminalPayout[key] = row
			}
		}
		if row.Quarantined && row.Payout != "" {
			omittedPayout[payoutKey(row)] = true
		}
	}
	for _, item := range input {
		row := item.Evidence
		if row.Currency != relationship.Currency {
			continue
		}
		side := "left"
		if row.AccountID != relationship.LeftID || (relationship.Kind == domain.ActivityPayout && row.Category == "payout_initiated") {
			if row.AccountID != relationship.RightID {
				continue
			}
			side = "right"
		}
		if relationship.Kind == domain.LedgerActivity && side == "left" &&
			((relationship.LedgerScope == "" && row.Reference == "") || (relationship.LedgerScope != "" && row.LedgerAccount != relationship.LedgerScope)) {
			continue
		}
		if settlement && !row.Quarantined && isTerminalPayout(row.Category) {
			// Lifecycle evidence can arrive on its own, before the original report.
			item.Remaining = row.Net
			e.find(row.Category, item, e.payoutReview(side, item, row))
			continue
		}
		if relationship.Kind == domain.PayoutBank && side == "right" && row.Category == "bank_fee" && !row.Quarantined {
			if e.inside(item) && row.Net != 0 {
				item.Remaining = row.Net
				e.countInScope(side, row.Net, row.Net)
				trace := e.trace("bank_fee", "unresolved", nil, []Item{item})
				trace.Predicates = []string{"separately booked bank fee", "requires independent adjustment review"}
				e.find("bank_fee_unresolved", item, trace)
			}
			continue
		}
		capacity, eligible := Capacity(relationship.Kind, side, row)
		if eligible && e.inside(item) {
			e.countInScope(side, capacity, item.Remaining)
		}
		if terminal, found := terminalPayout[payoutKey(row)]; eligible && found {
			e.find(terminal.Category, item, e.payoutReview(side, item, terminal))
			continue
		}
		if !eligible || item.Remaining == 0 {
			continue
		}
		if side == "left" {
			left = append(left, item)
		} else {
			right = append(right, item)
		}
	}
	order := func(items []Item) {
		sort.Slice(items, func(i, j int) bool {
			a, b := items[i].Evidence, items[j].Evidence
			if !a.Effective.Equal(b.Effective) {
				return a.Effective.Before(b.Effective)
			}
			return a.ID < b.ID
		})
	}
	order(left)
	order(right)
	sort.Slice(e.result.Findings, func(i, j int) bool { return e.result.Findings[i].EvidenceID < e.result.Findings[j].EvidenceID })
	if relationship.Kind == domain.ActivityPayout {
		e.rollup(left, right, omittedPayout)
	} else {
		e.pairs(left, right, false)
		e.pairs(left, right, true)
		e.referenceSplits(left, right)
		e.combinations(left, right)
	}
	missing := map[string][2]string{
		domain.LedgerActivity: {"missing_in_processor", "missing_in_ledger"},
		domain.ActivityPayout: {"missing_payout_attribution", "incomplete_payout"},
		domain.PayoutBank:     {"missing_in_bank", "unattributed_bank_movement"},
	}[relationship.Kind]
	for i, items := range [][]Item{left, right} {
		for _, item := range items {
			if e.ctx.Err() != nil {
				return e.result
			}
			if !e.blocked[item.Evidence.ID] && e.inside(item) {
				kind := missing[i]
				if !before.IsZero() && e.calendar.ordinal(before)-e.calendar.ordinal(item.Evidence.Effective) <= int64(rule.WindowDays) {
					kind = "pending_in_settlement_window"
				}
				e.find(kind, item, e.trace("unmatched", "unresolved", []Item{item}, nil))
			}
		}
	}
	e.result.Balances = e.summarizeBalances()
	return e.result
}

func payoutKey(row domain.Evidence) string {
	return strconv.FormatInt(row.AccountID, 10) + ":" + row.Payout
}

func isTerminalPayout(category string) bool {
	return category == "payout_failed" || category == "payout_reversed"
}

func (e *engine) payoutReview(side string, item Item, terminal domain.Evidence) domain.Trace {
	var left, right []Item
	if side == "left" {
		left = []Item{item}
	} else {
		right = []Item{item}
	}
	trace := e.trace("payout_lifecycle", "unresolved", left, right)
	trace.Predicates = []string{"processor reported a failed or reversed payout", "review any existing allocation"}
	trace.ControlIDs = []int64{terminal.ID}
	return trace
}

func (e *engine) inside(item Item) bool {
	t := item.Evidence.Effective
	return (e.after.IsZero() || !t.Before(e.after)) && (e.before.IsZero() || t.Before(e.before))
}

func (e *engine) linked(left, right []Item) bool {
	for _, set := range [][]Item{left, right} {
		for _, item := range set {
			if e.inside(item) {
				return true
			}
		}
	}
	return false
}

func sum(items []Item) *big.Int {
	total := new(big.Int)
	for _, item := range items {
		total.Add(total, big.NewInt(item.Remaining))
	}
	return total
}

func (e *engine) trace(pass, outcome string, left, right []Item) domain.Trace {
	trace := domain.Trace{
		RuleID: e.rule.ID, Pass: pass, Outcome: outcome, Provenance: "unresolved",
		WindowDays: e.rule.WindowDays, DayBasis: e.calendar.basis(), Tolerance: "0", LeftAmount: sum(left).String(), RightAmount: sum(right).String(),
		Predicates:  []string{"configured relationship", "same currency", "eligible evidence", "exact signed conservation"},
		EvidenceIDs: []int64{},
	}
	for _, set := range [][]Item{left, right} {
		for _, item := range set {
			trace.EvidenceIDs = append(trace.EvidenceIDs, item.Evidence.ID)
		}
	}
	if len(left) == 1 && len(right) == 1 {
		delta := int(e.calendar.ordinal(right[0].Evidence.Effective) - e.calendar.ordinal(left[0].Evidence.Effective))
		trace.DateDifferenceDays = &delta
	}
	return trace
}

func (e *engine) find(kind string, item Item, trace domain.Trace) {
	if !e.inside(item) || e.blocked[item.Evidence.ID] {
		return
	}
	e.blocked[item.Evidence.ID] = true
	severity := "warning"
	if kind == "pending_in_settlement_window" {
		severity = "info"
	}
	e.result.Findings = append(e.result.Findings, domain.Finding{Kind: kind, Severity: severity, EvidenceID: item.Evidence.ID, Trace: trace})
}

func (e *engine) match(left, right []Item, trace domain.Trace) {
	if !e.linked(left, right) {
		return
	}
	legs := make([]domain.Leg, 0, len(left)+len(right))
	for i, set := range [][]Item{left, right} {
		side := [2]string{"left", "right"}[i]
		for _, item := range set {
			e.blocked[item.Evidence.ID] = true
			legs = append(legs, domain.Leg{EvidenceID: item.Evidence.ID, Side: side, Units: item.Remaining})
			if e.inside(item) {
				e.countAllocation(side, item.Remaining)
			}
		}
	}
	trace.Outcome = "matched"
	e.result.Matches = append(e.result.Matches, domain.Match{Legs: legs, Trace: trace})
}

func keys(e domain.Evidence, normal bool) []string {
	fields := []string{e.Reference}
	switch e.Category {
	case "ledger_posting", "charge_captured", "payout_initiated":
		fields = append(fields, e.SourceID, e.Related, e.Payout)
	case "refund_issued", "refund_reversed":
		fields = append(fields, e.SourceID)
	}
	out := make([]string, 0, len(fields))
	for _, value := range fields {
		if normal {
			value = normalizeReference(value)
		}
		if value != "" {
			out = append(out, value)
		}
	}
	return out
}

func normalizeReference(value string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + 32
		}
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') {
			return r
		}
		return -1
	}, value)
}

func (e *engine) pairs(left, right []Item, normalized bool) {
	pass := "exact_reference"
	if normalized {
		pass = "composite_reference"
	}
	index := make(map[string][]Item)
	for _, item := range right {
		if !e.blocked[item.Evidence.ID] {
			for _, key := range keys(item.Evidence, normalized) {
				index[key] = append(index[key], item)
			}
		}
	}
	type candidates struct {
		left       Item
		good, bad  []Item
		incomplete bool
	}
	all := make([]candidates, 0, len(left))
	degrees := make(map[int64]int)
	for _, item := range left {
		if e.ctx.Err() != nil {
			return
		}
		if e.blocked[item.Evidence.ID] {
			continue
		}
		c := candidates{left: item}
		seen := make(map[int64]bool)
		for _, key := range keys(item.Evidence, normalized) {
			for _, other := range index[key] {
				if seen[other.Evidence.ID] {
					continue
				}
				seen[other.Evidence.ID] = true
				if len(seen) > e.rule.MaxPool {
					c.incomplete = true
					break
				}
				if other.Remaining == item.Remaining && e.near(item, other) {
					c.good = append(c.good, other)
				} else {
					c.bad = append(c.bad, other)
				}
				degrees[other.Evidence.ID]++
			}
			if c.incomplete {
				break
			}
		}
		if len(seen) != 0 {
			all = append(all, c)
		}
	}
	// Incomplete reference enumeration makes all matches in that pass provisional.
	for _, c := range all {
		if c.incomplete {
			for _, entry := range all {
				trace := e.trace(pass, "incomplete", []Item{entry.left}, append(entry.good, entry.bad...))
				trace.Incomplete = true
				trace.Candidates = len(entry.good) + len(entry.bad)
				e.find("candidate_pool_exceeded", entry.left, trace)
			}
			for _, item := range right {
				trace := e.trace(pass, "incomplete", nil, []Item{item})
				trace.Incomplete = true
				trace.Predicates = append(trace.Predicates, "reference pass exceeded its candidate limit")
				e.find("candidate_pool_exceeded", item, trace)
				e.blocked[item.Evidence.ID] = true
			}
			return
		}
	}
	for _, c := range all {
		trace := e.trace(pass, "unresolved", []Item{c.left}, append(c.good, c.bad...))
		trace.Candidates, trace.Rejected = len(c.good)+len(c.bad), len(c.bad)
		trace.Predicates = append(trace.Predicates, "shared reference", "configured date window")
		if len(c.good) == 1 && len(c.bad) == 0 && degrees[c.good[0].Evidence.ID] == 1 {
			trace.Provenance = "source_reference"
			if normalized {
				trace.Provenance = "inferred_normalized_reference"
			}
			e.match([]Item{c.left}, c.good, trace)
			continue
		}
		if len(c.good) > 0 {
			trace.Ambiguous = true
			e.find("ambiguous_candidate", c.left, trace)
			for _, other := range append(c.good, c.bad...) {
				e.find("ambiguous_candidate", other, trace)
			}
		}
		// Unequal exact-reference legs may represent a split. They remain eligible
		// for bounded search, which applies account, window and conservation checks.
	}
}

func (e *engine) near(a, b Item) bool {
	d := e.calendar.ordinal(b.Evidence.Effective) - e.calendar.ordinal(a.Evidence.Effective)
	return d >= -int64(e.rule.WindowDays) && d <= int64(e.rule.WindowDays)
}

func (e *engine) rollup(left, right []Item, omitted map[string]bool) {
	payouts, batches := make(map[string][]Item), make(map[string][]Item)
	for _, item := range right {
		payouts[payoutKey(item.Evidence)] = append(payouts[payoutKey(item.Evidence)], item)
	}
	for _, item := range left {
		batches[payoutKey(item.Evidence)] = append(batches[payoutKey(item.Evidence)], item)
	}
	for _, payout := range right {
		if e.ctx.Err() != nil {
			return
		}
		key := payoutKey(payout.Evidence)
		items := batches[key]
		trace := e.trace("payout_rollup", "unresolved", items, []Item{payout})
		trace.Candidates = len(items)
		trace.Predicates = append(trace.Predicates, "processor attribution", "independent item-count control")
		if payout.Evidence.Payout == "" || len(payouts[key]) != 1 || omitted[key] || payout.Evidence.ControlRef == "" || payout.Evidence.ControlCount == 0 || payout.Evidence.ControlCount != len(items) || trace.LeftAmount != trace.RightAmount {
			trace.Incomplete = true
			if e.linked(items, []Item{payout}) {
				e.find("incomplete_payout", payout, trace)
				for _, item := range items {
					e.find("incomplete_payout", item, trace)
				}
			}
			continue
		}
		trace.Provenance = "source_attributed_and_counted"
		trace.ControlIDs = []int64{payout.Evidence.ID}
		e.match(items, []Item{payout}, trace)
	}
}
