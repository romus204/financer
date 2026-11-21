package income

import (
	"testing"
	"time"

	"financer/internal/storage"
)

func date(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }

var salary = storage.Salary{Currency: "RUB", Amount: 10000000, AdvanceDay: 20, PayDay: 5}

type want struct {
	date   time.Time
	kind   Kind
	amount int64
}

func check(t *testing.T, got []Payment, wants []want) {
	t.Helper()
	if len(got) != len(wants) {
		t.Fatalf("got %d payments, want %d: %+v", len(got), len(wants), got)
	}
	for i, w := range wants {
		g := got[i]
		if !g.Date.Equal(w.date) || g.Kind != w.kind || g.Amount != w.amount {
			t.Errorf("payment %d = %s kind %d %d, want %s kind %d %d", i,
				g.Date.Format("2006-01-02"), g.Kind, g.Amount, w.date.Format("2006-01-02"), w.kind, w.amount)
		}
	}
}

func TestScheduleWithoutVacation(t *testing.T) {
	// November 2026: 20 working days, 9 of them in the first half.
	// December 2026: 22 working days, 11 in the first half.
	got := Schedule(salary, nil, date(2026, 12, 1), date(2026, 12, 31))
	check(t, got, []want{
		{date(2026, 12, 4), Salary, 5500000},   // 5 December is Saturday
		{date(2026, 12, 18), Advance, 5000000}, // 20 December is Sunday
		{date(2026, 12, 30), Salary, 5000000},  // 5 January is a holiday, paid before New Year
	})
	if p := got[0]; p.Worked != 11 || p.Full != 11 || p.Total != 20 || !p.Period.Equal(date(2026, 11, 1)) {
		t.Errorf("november salary = %+v", p)
	}
}

func TestScheduleWithVacation(t *testing.T) {
	vac := storage.Vacation{Start: date(2026, 12, 14), End: date(2026, 12, 27)}
	got := Schedule(salary, []storage.Vacation{vac}, date(2026, 12, 1), date(2026, 12, 31))
	// Worked 9 of 11 days in the first half and 3 of 11 in the second.
	check(t, got, []want{
		{date(2026, 12, 4), Salary, 5500000},
		{date(2026, 12, 11), VacationPay, 4778157}, // 100 000 / 29,3 × 14
		{date(2026, 12, 18), Advance, 4090909},
		{date(2026, 12, 30), Salary, 5454545 - 4090909},
	})
	if p := got[2]; p.Worked != 9 || p.Full != 11 {
		t.Errorf("advance = %+v", p)
	}
}

func TestScheduleWithoutAdvance(t *testing.T) {
	s := storage.Salary{Currency: "RUB", Amount: 10000000, PayDay: 10}
	got := Schedule(s, nil, date(2026, 12, 1), date(2026, 12, 31))
	check(t, got, []want{
		{date(2026, 12, 10), Salary, 10000000},
		{date(2026, 12, 30), Salary, 10000000}, // 10 January 2027 falls on the holidays
	})
	if !got[0].Period.Equal(date(2026, 11, 1)) {
		t.Errorf("period = %s, want November", got[0].Period)
	}
}

func TestScheduleEndOfMonthPayDay(t *testing.T) {
	// A salary on the 30th is for the same month; in February it is paid on the last day.
	s := storage.Salary{Currency: "RUB", Amount: 10000000, AdvanceDay: 15, PayDay: 30}
	got := Schedule(s, nil, date(2027, 2, 1), date(2027, 2, 28))
	if len(got) != 2 {
		t.Fatalf("got %+v", got)
	}
	if !got[0].Date.Equal(date(2027, 2, 15)) || got[0].Kind != Advance || !got[0].Period.Equal(date(2027, 2, 1)) {
		t.Errorf("advance = %+v", got[0])
	}
	// 28 February 2027 is Sunday.
	if !got[1].Date.Equal(date(2027, 2, 26)) || got[1].Kind != Salary || !got[1].Period.Equal(date(2027, 2, 1)) {
		t.Errorf("salary = %+v", got[1])
	}
}

func TestPaidDaysSkipsHolidays(t *testing.T) {
	v := storage.Vacation{Start: date(2026, 12, 28), End: date(2027, 1, 18)}
	if got := PaidDays(v); got != 14 { // 22 days, 8 of them January holidays
		t.Errorf("PaidDays = %d, want 14", got)
	}
}

func TestMonthAddsUpToSalary(t *testing.T) {
	for m := date(2025, 1, 1); m.Year() < 2028; m = m.AddDate(0, 1, 0) {
		var sum int64
		for _, p := range Schedule(salary, nil, m.AddDate(0, 0, 1), m.AddDate(0, 2, 0)) {
			if p.Period.Equal(m) {
				sum += p.Amount
			}
		}
		if sum != salary.Amount {
			t.Errorf("%s: paid %d, want %d", m.Format("2006-01"), sum, salary.Amount)
		}
	}
}

func TestEarlyAdvanceIsForPreviousMonth(t *testing.T) {
	// An advance on the 5th is for the first half of the previous month.
	s := storage.Salary{Currency: "RUB", Amount: 10000000, AdvanceDay: 5, PayDay: 20}
	got := Schedule(s, nil, date(2026, 12, 1), date(2026, 12, 20))
	if len(got) != 2 || got[0].Kind != Advance || !got[0].Period.Equal(date(2026, 11, 1)) ||
		got[1].Kind != Salary || !got[1].Period.Equal(date(2026, 11, 1)) {
		t.Errorf("got %+v", got)
	}
}
