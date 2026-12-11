package reconciliation

import (
	"sort"
	"time"

	"github.com/orivstelq/payment-reconciliation-workbench/internal/domain"
)

type settlementCalendar struct {
	business bool
	holidays []int64
}

func newCalendar(rule domain.Rule) settlementCalendar {
	calendar := settlementCalendar{business: rule.BusinessDays, holidays: make([]int64, 0, len(rule.Holidays))}
	for _, text := range rule.Holidays {
		// Run has validated the date format and uniqueness.
		date, _ := time.Parse(time.DateOnly, text)
		calendar.holidays = append(calendar.holidays, day(date))
	}
	sort.Slice(calendar.holidays, func(i, j int) bool { return calendar.holidays[i] < calendar.holidays[j] })
	return calendar
}

func day(t time.Time) int64 { return t.UTC().Truncate(24*time.Hour).Unix() / 86400 }

func (c settlementCalendar) ordinal(t time.Time) int64 {
	utcDay := day(t)
	if !c.business {
		return utcDay
	}
	// The Unix epoch falls on Thursday. Offset to a Monday-based week.
	week, index := (utcDay+3)/7, (utcDay+3)%7
	if index < 0 {
		week--
		index += 7
	}
	observed := sort.Search(len(c.holidays), func(i int) bool { return c.holidays[i] > utcDay })
	return week*5 + min(index, 4) - int64(observed)
}

func (c settlementCalendar) basis() string {
	if c.business {
		return "business_days"
	}
	return "calendar_days"
}

// SearchWindow bounds the calendar days needed to load every eligible neighbor,
// including a weekend near either boundary.
func SearchWindow(rule domain.Rule) time.Duration {
	days := rule.WindowDays
	if rule.BusinessDays {
		days += len(rule.Holidays)
		days += 2 * (days/5 + 1)
	}
	return time.Duration(days) * 24 * time.Hour
}
