package timesheet

import "time"

// Official mainland China public holidays and makeup workdays.
// Source notices: 国办发明电〔2025〕7号 and 国办发明电〔2026〕10号.
func officialCalendar() map[string]bool {
	days := make(map[string]bool)
	for _, period := range []struct {
		year          int
		month         time.Month
		start, length int
	}{
		{2026, time.January, 1, 3},
		{2026, time.February, 15, 9},
		{2026, time.April, 4, 3},
		{2026, time.May, 1, 5},
		{2026, time.June, 19, 3},
		{2026, time.September, 25, 3},
		{2026, time.October, 1, 7},
		{2027, time.January, 1, 3},
		{2027, time.February, 5, 9},
		{2027, time.April, 3, 3},
		{2027, time.May, 1, 5},
		{2027, time.June, 9, 1},
		{2027, time.September, 15, 1},
		{2027, time.October, 1, 7},
	} {
		for i := range period.length {
			date := time.Date(period.year, period.month, period.start+i, 0, 0, 0, 0, time.UTC)
			days[date.Format(dayLayout)] = false
		}
	}
	for _, date := range []string{
		"2026-01-04", "2026-02-14", "2026-02-28", "2026-05-09", "2026-09-20", "2026-10-10",
		"2027-01-31", "2027-02-14", "2027-05-08", "2027-09-26", "2027-10-09",
	} {
		days[date] = true
	}
	return days
}
