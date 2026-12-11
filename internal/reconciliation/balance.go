package reconciliation

import "math/big"

// Balance accounts for one side and sign of the eligible evidence in the run's
// date range. Amounts are exact strings even when their sums exceed int64.
type Balance struct {
	Side               string
	Sign               string
	SourceUnits        string
	PriorUnits         string
	NewUnits           string
	UnresolvedUnits    string
	UnresolvedEvidence int
}

type balanceGroup struct {
	side     string
	negative bool
}

type balanceTotals struct {
	source, available, matched big.Int
	unresolved                 int
}

func (e *engine) countInScope(side string, capacity, remaining int64) {
	key := balanceGroup{side, capacity < 0}
	group := e.balances[key]
	if group == nil {
		group = &balanceTotals{}
		e.balances[key] = group
	}
	group.source.Add(&group.source, big.NewInt(capacity))
	group.available.Add(&group.available, big.NewInt(remaining))
	if remaining != 0 {
		group.unresolved++
	}
}

func (e *engine) countAllocation(side string, units int64) {
	// Automatic allocations consume a row's full remaining amount.
	group := e.balances[balanceGroup{side, units < 0}]
	group.matched.Add(&group.matched, big.NewInt(units))
	group.unresolved--
}

func (e *engine) summarizeBalances() []Balance {
	result := make([]Balance, 0, len(e.balances))
	for _, side := range []string{"left", "right"} {
		for _, sign := range []string{"positive", "negative"} {
			if sum := e.balances[balanceGroup{side, sign == "negative"}]; sum != nil {
				result = append(result, Balance{
					Side: side, Sign: sign, SourceUnits: sum.source.String(),
					PriorUnits:         new(big.Int).Sub(&sum.source, &sum.available).String(),
					NewUnits:           sum.matched.String(),
					UnresolvedUnits:    new(big.Int).Sub(&sum.available, &sum.matched).String(),
					UnresolvedEvidence: sum.unresolved,
				})
			}
		}
	}
	return result
}
