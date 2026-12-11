package domain

import (
	"errors"
	"time"
)

const (
	LedgerActivity = "ledger_activity"
	ActivityPayout = "activity_payout"
	PayoutBank     = "payout_bank"
)

var (
	ErrInvalid   = errors.New("invalid request")
	ErrConflict  = errors.New("state conflict")
	ErrNotFound  = errors.New("record not found")
	ErrForbidden = errors.New("permission denied")
	ErrLease     = errors.New("worker lease no longer valid")
)

type Evidence struct {
	ID             int64
	AccountID      int64
	ImportID       int64
	Row            int
	Format         string
	SourceID       string
	Reference      string
	Related        string
	Payout         string
	Category       string
	SourceCategory string
	Currency       string
	Effective      time.Time
	Available      *time.Time
	ValueDate      *time.Time
	Gross          int64 `json:",string"`
	Fee            int64 `json:",string"`
	Net            int64 `json:",string"`
	Journal        string
	LedgerAccount  string
	Direction      string
	BankScope      string `json:"-"`
	ControlRef     string `json:",omitempty"`
	ControlCount   int    `json:",omitempty"`
	Quarantined    bool
	Ingested       time.Time
	Sequence       int64
}

type Relationship struct {
	LedgerScope string
	ID          int64
	EntityID    int64
	LeftID      int64
	RightID     int64
	Kind        string
	Currency    string
	Label       string
}

type Rule struct {
	ID             int64
	RelationshipID int64
	WindowDays     int
	MaxPool        int
	MaxSubset      int
	Budget         int
	BusinessDays   bool     `json:",omitempty"`
	Holidays       []string `json:",omitempty"`
}

func (r Rule) Valid() bool {
	if r.WindowDays < 0 || r.WindowDays > 60 || r.MaxPool < 2 || r.MaxPool > 60 ||
		r.MaxSubset < 2 || r.MaxSubset > 8 || r.Budget < 10 || r.Budget > 200000 ||
		len(r.Holidays) > 128 || (!r.BusinessDays && len(r.Holidays) > 0) {
		return false
	}
	seen := make(map[string]bool, len(r.Holidays))
	for _, value := range r.Holidays {
		date, err := time.Parse(time.DateOnly, value)
		if err != nil || date.Format(time.DateOnly) != value || date.Weekday() == time.Saturday || date.Weekday() == time.Sunday || seen[value] {
			return false
		}
		seen[value] = true
	}
	return true
}

type Leg struct {
	EvidenceID int64
	Side       string
	Units      int64 `json:",string"`
}

type Trace struct {
	RuleID             int64
	Pass               string
	Outcome            string
	Provenance         string
	Predicates         []string
	LeftAmount         string
	RightAmount        string
	WindowDays         int
	DateDifferenceDays *int   `json:",omitempty"`
	DayBasis           string `json:",omitempty"`
	Tolerance          string
	Candidates         int
	Rejected           int
	Operations         int
	Incomplete         bool
	Ambiguous          bool
	EvidenceIDs        []int64
	ControlIDs         []int64 `json:",omitempty"`
	FeeScheduleID      int64   `json:",omitempty"`
}

type Match struct {
	Legs  []Leg
	Trace Trace
}

type Finding struct {
	Kind       string
	Severity   string
	EvidenceID int64
	Trace      Trace
}
