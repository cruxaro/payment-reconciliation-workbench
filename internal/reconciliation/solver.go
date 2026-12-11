package reconciliation

import (
	"math/big"
	"sort"
)

type sided struct {
	Item
	left bool
}

func (e *engine) combinations(left, right []Item) {
	sorted := make([]sided, 0, len(left)+len(right))
	for _, item := range left {
		if !e.blocked[item.Evidence.ID] {
			sorted = append(sorted, sided{item, true})
		}
	}
	for _, item := range right {
		if !e.blocked[item.Evidence.ID] {
			sorted = append(sorted, sided{item, false})
		}
	}
	sort.Slice(sorted, func(i, j int) bool {
		a, b := sorted[i].Evidence, sorted[j].Evidence
		if !a.Effective.Equal(b.Effective) {
			return a.Effective.Before(b.Effective)
		}
		return a.ID < b.ID
	})
	for start := 0; start < len(sorted); {
		if e.ctx.Err() != nil {
			return
		}
		end := start + 1
		for end < len(sorted) && e.near(sorted[end-1].Item, sorted[end].Item) {
			end++
		}
		e.solve(sorted[start:end], false)
		start = end
	}
}

type subset struct {
	items []Item
	key   string
}
type pair struct{ left, right []Item }

func (e *engine) solve(component []sided, anchored bool) {
	var left, right []Item
	for _, item := range component {
		if item.left {
			left = append(left, item.Item)
		} else {
			right = append(right, item.Item)
		}
	}
	if len(left) == 0 || len(right) == 0 || !e.linked(left, right) {
		return
	}
	trace := e.trace("bounded_subset", "unresolved", nil, nil)
	trace.Candidates = len(component)
	trace.Predicates = append(trace.Predicates, "configured date window", "non-overlapping unique subset")
	mark := func(kind string, incomplete bool) {
		trace.Incomplete = incomplete
		trace.Ambiguous = !incomplete
		for _, item := range component {
			current := trace
			current.EvidenceIDs = []int64{item.Evidence.ID}
			e.find(kind, item.Item, current)
		}
	}
	if len(component) > e.rule.MaxPool {
		mark("candidate_pool_exceeded", true)
		return
	}
	const maxSubsets = 40000
	index := make(map[string][][]Item)
	references := make(map[int64]string)
	if !anchored {
		for _, item := range component {
			references[item.Evidence.ID] = normalizeReference(item.Evidence.Reference)
		}
	}
	competing := make(map[int64]pair)
	rightCount := 0
	sets := make([]pair, 0)
	remaining := e.rule.Budget
	completeRight := enumerate(right, e.rule.MaxSubset, &remaining, func(s subset) bool {
		if e.ctx.Err() != nil || rightCount >= maxSubsets {
			return false
		}
		rightCount++
		index[s.key] = append(index[s.key], s.items)
		return true
	})
	completeLeft := false
	if completeRight {
		completeLeft = enumerate(left, e.rule.MaxSubset, &remaining, func(s subset) bool {
			for _, possible := range index[s.key] {
				if remaining == 0 || len(sets) >= maxSubsets || e.ctx.Err() != nil {
					return false
				}
				remaining--
				if len(s.items)+len(possible) > e.rule.MaxSubset {
					continue
				}
				compatible, conflicting := true, false
				for _, a := range s.items {
					leftRef := references[a.Evidence.ID]
					for _, b := range possible {
						if !e.near(a, b) {
							compatible = false
						}
						rightRef := references[b.Evidence.ID]
						if leftRef != "" && rightRef != "" && leftRef != rightRef {
							conflicting = true
						}
					}
				}
				if !compatible || !e.linked(s.items, possible) {
					continue
				}
				candidate := pair{s.items, possible}
				if !conflicting {
					sets = append(sets, candidate)
					continue
				}
				for _, side := range [][]Item{candidate.left, candidate.right} {
					for _, item := range side {
						if _, seen := competing[item.Evidence.ID]; !seen {
							competing[item.Evidence.ID] = candidate
						}
					}
				}
			}
			return e.ctx.Err() == nil
		})
	}
	trace.Operations = e.rule.Budget - remaining
	if !completeRight || !completeLeft {
		mark("solver_budget_exceeded", true)
		return
	}
	usage := make(map[int64]int)
	for _, p := range sets {
		for _, item := range p.left {
			usage[item.Evidence.ID]++
		}
		for _, item := range p.right {
			usage[item.Evidence.ID]++
		}
	}
	for _, p := range sets {
		result := e.trace("bounded_subset", "unresolved", p.left, p.right)
		result.Candidates, result.Operations, result.Predicates = trace.Candidates, trace.Operations, trace.Predicates
		result.Provenance = "mathematically_inferred"
		if anchored {
			result.Provenance = "inferred_reference_allocation"
			result.Predicates = append(result.Predicates, "shared exact source reference")
		}
		shared := false
		for _, id := range result.EvidenceIDs {
			if usage[id] > 1 {
				shared = true
			}
		}
		if shared {
			result.Ambiguous = true
			for _, item := range append(append([]Item{}, p.left...), p.right...) {
				e.find("overlapping_candidates", item, result)
			}
		} else {
			e.match(p.left, p.right, result)
		}
	}
	for _, item := range component {
		if candidate, found := competing[item.Evidence.ID]; found && !e.blocked[item.Evidence.ID] {
			result := e.trace("bounded_subset", "unresolved", candidate.left, candidate.right)
			result.Predicates = append(result.Predicates, "conflicting explicit references")
			e.find("conflicting_reference", item.Item, result)
		}
	}
}

func enumerate(items []Item, limit int, budget *int, visit func(subset) bool) bool {
	selection := make([]Item, 0, limit)
	var walk func(int, *big.Int) bool
	walk = func(at int, total *big.Int) bool {
		if len(selection) == limit {
			return true
		}
		for i := at; i < len(items); i++ {
			if *budget == 0 {
				return false
			}
			*budget--
			next := new(big.Int).Add(total, big.NewInt(items[i].Remaining))
			selection = append(selection, items[i])
			if !visit(subset{append([]Item{}, selection...), next.String()}) || !walk(i+1, next) {
				return false
			}
			selection = selection[:len(selection)-1]
		}
		return true
	}
	return walk(0, new(big.Int))
}

// Reference components run ahead of amount-only search. A payout with a
// first-party reference cannot absorb movements bearing a competing anchor.
func (e *engine) referenceSplits(left, right []Item) {
	byRef := make(map[string][]sided)
	for side, items := range [][]Item{left, right} {
		for _, item := range items {
			if e.blocked[item.Evidence.ID] || item.Evidence.Reference == "" {
				continue
			}
			byRef[item.Evidence.Reference] = append(byRef[item.Evidence.Reference], sided{item, side == 0})
		}
	}
	references := make([]string, 0, len(byRef))
	for reference := range byRef {
		references = append(references, reference)
	}
	sort.Strings(references)
	for _, reference := range references {
		if e.ctx.Err() != nil {
			return
		}
		component := byRef[reference]
		var l, r int
		for _, item := range component {
			if item.left {
				l++
			} else {
				r++
			}
		}
		if l == 0 || r == 0 {
			continue
		}
		e.solve(component, true)
		for _, item := range component {
			trace := e.trace("reference_split", "unresolved", []Item{item.Item}, nil)
			trace.Candidates = len(component)
			e.find("amount_or_timing_mismatch", item.Item, trace)
		}
	}
}
