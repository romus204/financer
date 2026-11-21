// Package income computes the planned salary payments: the advance and the salary
// proportional to the working days, and the vacation pay.
package income

import (
	"slices"
	"time"

	"financer/internal/storage"
	"financer/internal/workcal"
)

type Kind int

const (
	Advance     Kind = iota // first half of the month
	Salary                  // second half of the month, or the whole month without an advance
	VacationPay             // vacation pay
)

// Payment is a single planned payment. Dates are calendar dates at midnight UTC.
type Payment struct {
	Date   time.Time
	Kind   Kind
	Amount int64

	// Advance and Salary: the month paid for (its first day), the working days worked
	// in the paid part of it, the working days in that part without vacations and the
	// working days of the whole month.
	Period              time.Time
	Worked, Full, Total int

	// VacationPay: the vacation and its paid days (calendar days without holidays).
	Vacation storage.Vacation
	Days     int
}

// Schedule returns the payments arriving from from to to inclusive, sorted by date.
func Schedule(s storage.Salary, vacs []storage.Vacation, from, to time.Time) []Payment {
	var res []Payment
	add := func(p Payment) {
		if p.Amount > 0 && !p.Date.Before(from) && !p.Date.After(to) {
			res = append(res, p)
		}
	}
	// A payment arrives at most a month after its period, and vacation pay before the vacation.
	for m := monthStart(from).AddDate(0, -1, 0); !m.After(to); m = m.AddDate(0, 1, 0) {
		last := m.AddDate(0, 1, -1)
		total := workcal.Workdays(m, last)
		if total == 0 || s.PayDay < 1 {
			continue
		}
		// The advance for days 1–15 is paid in the same month from the 15th on, otherwise
		// in the next one; the salary is paid in the same month from the 28th on.
		if s.AdvanceDay > 0 {
			mid := m.AddDate(0, 0, 14)
			w1, w2 := worked(m, mid, vacs), worked(mid.AddDate(0, 0, 1), last, vacs)
			full1 := workcal.Workdays(m, mid)
			adv := mulDiv(s.Amount, w1, total)
			add(Payment{Date: payDate(m, s.AdvanceDay, s.AdvanceDay >= 15), Kind: Advance, Amount: adv,
				Period: m, Worked: w1, Full: full1, Total: total})
			// The rest makes the month add up exactly to the monthly amount.
			add(Payment{Date: payDate(m, s.PayDay, s.PayDay >= 28), Kind: Salary, Amount: mulDiv(s.Amount, w1+w2, total) - adv,
				Period: m, Worked: w2, Full: total - full1, Total: total})
		} else {
			w := worked(m, last, vacs)
			add(Payment{Date: payDate(m, s.PayDay, s.PayDay >= 28), Kind: Salary, Amount: mulDiv(s.Amount, w, total),
				Period: m, Worked: w, Full: total, Total: total})
		}
	}
	for _, v := range vacs {
		add(Payment{Date: VacationPayDate(v), Kind: VacationPay, Amount: VacationPayAmount(s, v),
			Vacation: v, Days: PaidDays(v)})
	}
	slices.SortStableFunc(res, func(a, b Payment) int { return a.Date.Compare(b.Date) })
	return res
}

// VacationPayAmount estimates the vacation pay: the average daily earnings, the monthly
// amount divided by 29.3 (Article 139 of the Labour Code), times the paid days.
func VacationPayAmount(s storage.Salary, v storage.Vacation) int64 {
	return mulDiv(s.Amount*10, PaidDays(v), 293)
}

// PaidDays is the length of a vacation in calendar days without public holidays.
func PaidDays(v storage.Vacation) int {
	n := 0
	for d := v.Start; !d.After(v.End); d = d.AddDate(0, 0, 1) {
		if !workcal.IsHoliday(d) {
			n++
		}
	}
	return n
}

// VacationPayDate is when vacation pay arrives: three days before the vacation at the
// latest (Article 136 of the Labour Code), moved back to a working day.
func VacationPayDate(v storage.Vacation) time.Time {
	return workcal.PrevWorkday(v.Start.AddDate(0, 0, -3))
}

// worked counts the working days from start to end inclusive that are not on vacation.
func worked(start, end time.Time, vacs []storage.Vacation) int {
	n := 0
	for d := start; !d.After(end); d = d.AddDate(0, 0, 1) {
		if workcal.IsWorkday(d) && !slices.ContainsFunc(vacs, func(v storage.Vacation) bool {
			return !d.Before(v.Start) && !d.After(v.End)
		}) {
			n++
		}
	}
	return n
}

// payDate is the date of a payment for the month m on the given day of month: in m
// itself or in the next month. A day missing from a short month is its last day; a
// payment falling on a day off is made on the working day before it.
func payDate(m time.Time, day int, sameMonth bool) time.Time {
	if !sameMonth {
		m = m.AddDate(0, 1, 0)
	}
	last := m.AddDate(0, 1, -1).Day()
	return workcal.PrevWorkday(time.Date(m.Year(), m.Month(), min(day, last), 0, 0, 0, 0, time.UTC))
}

func monthStart(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// mulDiv returns a*n/d rounded to the nearest integer; a, n and d are non-negative.
func mulDiv(a int64, n, d int) int64 {
	return (a*int64(n)*2 + int64(d)) / (int64(d) * 2)
}

// Sum totals the payments.
func Sum(ps []Payment) int64 {
	var s int64
	for _, p := range ps {
		s += p.Amount
	}
	return s
}
