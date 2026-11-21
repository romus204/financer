// Package workcal is the Russian production calendar: which days are working days.
//
// Dates are calendar dates; only the year, month and day of a time.Time are used.
package workcal

import "time"

// holidays are the public holidays of Article 112 of the Labour Code.
var holidays = map[[2]int]bool{
	{1, 1}: true, {1, 2}: true, {1, 3}: true, {1, 4}: true, {1, 5}: true, {1, 6}: true, {1, 7}: true, {1, 8}: true,
	{2, 23}: true, {3, 8}: true, {5, 1}: true, {5, 9}: true, {6, 12}: true, {11, 4}: true,
}

// decreed are the days off moved by government decrees: extra days off on weekdays
// (true) and working weekends (false). Holidays falling on weekends are moved by the
// same decrees, so for these years the automatic rule is not applied.
var decreed = map[int]map[string]bool{
	2025: {
		"2025-05-02": true, "2025-05-08": true, "2025-06-13": true, "2025-11-03": true, "2025-12-31": true,
		"2025-11-01": false,
	},
	2026: {
		"2026-01-09": true, "2026-03-09": true, "2026-05-11": true, "2026-12-31": true,
	},
	2027: { // decree No. 1187 of 17.09.2026
		"2027-02-22": true, "2027-05-03": true, "2027-05-10": true, "2027-06-14": true, "2027-11-05": true, "2027-12-31": true,
		"2027-02-20": false,
	},
}

func weekend(d time.Time) bool {
	return d.Weekday() == time.Saturday || d.Weekday() == time.Sunday
}

// IsHoliday reports whether d is a public holiday. Holidays are not counted in the
// length of a vacation.
func IsHoliday(d time.Time) bool { return holidays[[2]int{int(d.Month()), d.Day()}] }

// IsWorkday reports whether d is a working day of the five-day week.
func IsWorkday(d time.Time) bool {
	if IsHoliday(d) {
		return false
	}
	if days, ok := decreed[d.Year()]; ok {
		if off, ok := days[d.Format("2006-01-02")]; ok {
			return !off
		}
		return !weekend(d)
	}
	return !weekend(d) && !movedHoliday(d)
}

// movedHoliday applies the rule for years without a decree: a holiday falling on a
// weekend moves to the next working day. The January weekends are distributed by
// decree only, so they are not moved.
func movedHoliday(d time.Time) bool {
	if weekend(d) {
		return false
	}
	// Walk back over the preceding days off: if one of them is a weekend holiday
	// outside January, its day off lands on d.
	for i := 1; i <= 3; i++ {
		p := d.AddDate(0, 0, -i)
		if !weekend(p) && !IsHoliday(p) {
			return false
		}
		if weekend(p) && IsHoliday(p) && p.Month() != time.January {
			return true
		}
	}
	return false
}

// Workdays counts the working days from start to end inclusive.
func Workdays(start, end time.Time) int {
	n := 0
	for d := start; !d.After(end); d = d.AddDate(0, 0, 1) {
		if IsWorkday(d) {
			n++
		}
	}
	return n
}

// PrevWorkday returns d if it is a working day, otherwise the nearest working day before it.
func PrevWorkday(d time.Time) time.Time {
	for !IsWorkday(d) {
		d = d.AddDate(0, 0, -1)
	}
	return d
}
