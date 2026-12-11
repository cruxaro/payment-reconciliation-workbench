package reconciliation

import (
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"slices"
	"strconv"

	"github.com/orivstelq/payment-reconciliation-workbench/internal/domain"
)

type EvidenceOutcome struct {
	Pass     string   `json:",omitempty"`
	Units    string   `json:",omitempty"`
	Findings []string `json:",omitempty"`

	group [sha256.Size]byte
}

type EvidenceDifference struct {
	EvidenceID  int64
	Baseline    EvidenceOutcome
	Alternative EvidenceOutcome
	Reasons     []string
}

type OutcomeComparison struct {
	Total int
	Items []EvidenceDifference
}

func indexOutcomes(result Result) map[int64]EvidenceOutcome {
	index := make(map[int64]EvidenceOutcome)
	for _, match := range result.Matches {
		legs := slices.Clone(match.Legs)
		slices.SortFunc(legs, func(a, b domain.Leg) int { return cmp.Compare(a.EvidenceID, b.EvidenceID) })
		// Allocation legs contain only integer IDs, units, and side strings.
		encoded, _ := json.Marshal(legs)
		digest := sha256.Sum256(encoded)
		for _, leg := range legs {
			index[leg.EvidenceID] = EvidenceOutcome{Pass: match.Trace.Pass, Units: strconv.FormatInt(leg.Units, 10), group: digest}
		}
	}
	for _, finding := range result.Findings {
		outcome := index[finding.EvidenceID]
		outcome.Findings = append(outcome.Findings, finding.Kind)
		index[finding.EvidenceID] = outcome
	}
	for id, outcome := range index {
		slices.Sort(outcome.Findings)
		outcome.Findings = slices.Compact(outcome.Findings)
		index[id] = outcome
	}
	return index
}

// CompareOutcomes reports decision changes by evidence ID. Numeric rule IDs,
// counters and incidental input order do not change the decision identity.
func CompareOutcomes(baseline, alternative Result) OutcomeComparison {
	const maximumShown = 2000
	before, after := indexOutcomes(baseline), indexOutcomes(alternative)
	ids := make([]int64, 0, max(len(before), len(after)))
	for id := range before {
		ids = append(ids, id)
	}
	for id := range after {
		if _, found := before[id]; !found {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	comparison := OutcomeComparison{Items: []EvidenceDifference{}}
	for _, id := range ids {
		a, b := before[id], after[id]
		var reasons []string
		switch {
		case a.Units == "" && b.Units != "":
			reasons = append(reasons, "allocation_added")
		case a.Units != "" && b.Units == "":
			reasons = append(reasons, "allocation_removed")
		case a.group != b.group:
			reasons = append(reasons, "allocation_group_changed")
		}
		if a.Pass != "" && b.Pass != "" && a.Pass != b.Pass {
			reasons = append(reasons, "matching_pass_changed")
		}
		if !slices.Equal(a.Findings, b.Findings) {
			reasons = append(reasons, "findings_changed")
		}
		if len(reasons) == 0 {
			continue
		}
		comparison.Total++
		if len(comparison.Items) < maximumShown {
			comparison.Items = append(comparison.Items, EvidenceDifference{EvidenceID: id, Baseline: a, Alternative: b, Reasons: reasons})
		}
	}
	return comparison
}
