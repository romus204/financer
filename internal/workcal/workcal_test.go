package workcal

import (
	"testing"
	"time"
)

func date(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }

func TestWorkdaysPerYear(t *testing.T) {
	// Official production calendars: 247 working days in each of these years.
	for _, y := range []int{2025, 2026, 2027} {
		if got := Workdays(date(y, 1, 1), date(y, 12, 31)); got != 247 {
			t.Errorf("%d: %d working days, want 247", y, got)
		}
	}
}

func TestIsWorkday(t *testing.T) {
	cases := []struct {
		d    time.Time
		want bool
	}{
		{date(2026, 1, 9), false},   // moved from Saturday 3 January
		{date(2026, 1, 12), true},   // first working day of 2026
		{date(2026, 3, 9), false},   // 8 March falls on Sunday
		{date(2026, 11, 4), false},  // holiday
		{date(2026, 11, 21), false}, // Saturday
		{date(2026, 12, 30), true},
		{date(2026, 12, 31), false},
		{date(2025, 11, 1), true},  // working Saturday
		{date(2025, 2, 24), true},  // 23 February 2025 was moved to 8 May, not to Monday
		{date(2027, 2, 20), true},  // working Saturday
		{date(2027, 2, 22), false}, // moved from 20 February
		// Without a decree a weekend holiday moves to the next working day.
		{date(2030, 2, 25), false}, // 23 February 2030 is Saturday
		{date(2030, 2, 26), true},
	}
	for _, c := range cases {
		if got := IsWorkday(c.d); got != c.want {
			t.Errorf("IsWorkday(%s) = %v, want %v", c.d.Format("2006-01-02"), got, c.want)
		}
	}
}

func TestPrevWorkday(t *testing.T) {
	if got := PrevWorkday(date(2027, 1, 5)); !got.Equal(date(2026, 12, 30)) {
		t.Errorf("PrevWorkday(5 Jan 2027) = %s, want 2026-12-30", got.Format("2006-01-02"))
	}
	if got := PrevWorkday(date(2026, 12, 1)); !got.Equal(date(2026, 12, 1)) {
		t.Errorf("a working day must stay as is, got %s", got.Format("2006-01-02"))
	}
}
