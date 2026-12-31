package main

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// scanDate is one moment a scan runs the command at.
type scanDate struct {
	Name string
	Time time.Time
	Why  string
}

// scanDates returns the built-in dates that come next after now. Daylight saving
// changes are those of now's location, and are left out if it has none.
func scanDates(now time.Time) []scanDate {
	loc := now.Location()
	noon := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 12, 0, 0, 0, loc) }

	// The 31st, where "a month from now" lands in the wrong month.
	monthEnd := noon(now.Year(), now.Month(), 31)
	for m := now.Month(); monthEnd.Day() != 31 || !monthEnd.After(now); m++ {
		monthEnd = noon(now.Year(), m, 31)
	}
	leap := noon(now.Year(), time.February, 29)
	for y := now.Year(); leap.Day() != 29 || !leap.After(now); y++ {
		leap = noon(y, time.February, 29)
	}
	newYear := time.Date(now.Year()+1, time.January, 1, 0, 0, 0, 0, loc)

	eve := newYear.Add(-5 * time.Second)
	if !eve.After(now) {
		eve = newYear.AddDate(1, 0, 0).Add(-5 * time.Second)
	}

	dates := []scanDate{
		{"month-end", monthEnd, "the 31st of a month"},
		{"new-year-eve", eve, "5 seconds before the new year"},
		{"new-year", noon(now.Year()+1, time.January, 1), "1 January"},
		{"leap-day", leap, "29 February"},
	}

	// The next two changes of the clocks, one in each direction.
	at := now
	for range 2 {
		_, end := at.ZoneBounds()
		if end.IsZero() || end.After(now.AddDate(2, 0, 0)) {
			break
		}
		_, before := end.Add(-time.Second).Zone()
		_, after := end.Zone()
		d := scanDate{"clocks-forward", noon(end.Date()), "a day with an hour missing"}
		if after < before {
			d = scanDate{"clocks-back", noon(end.Date()), "a day with an hour repeated"}
		}
		if after != before {
			dates = append(dates, d)
		}
		at = end
	}

	dates = append(dates, scanDate{"in-1-year", now.AddDate(1, 0, 1).Truncate(time.Second), "certificates and other test data expire"})
	if y2038 := time.Date(2038, time.January, 20, 12, 0, 0, 0, loc); y2038.After(now) {
		dates = append(dates, scanDate{"year-2038", y2038, "past the limit of 32-bit time"})
	}
	return dates
}

// pickDates keeps the named dates, in the order of dates.
func pickDates(dates []scanDate, names string) ([]scanDate, error) {
	want := map[string]bool{}
	for _, n := range strings.Split(names, ",") {
		want[strings.TrimSpace(n)] = true
	}
	var out []scanDate
	for _, d := range dates {
		if want[d.Name] {
			out = append(out, d)
			delete(want, d.Name)
		}
	}
	for n := range want {
		return nil, fmt.Errorf("--only: no date is called %q; see epochd scan --list", n)
	}
	return out, nil
}

// parseScanDate reads an --at value: a date, taken at noon in loc, or RFC 3339.
func parseScanDate(s string, loc *time.Location) (scanDate, error) {
	if t, err := time.Parse(time.DateOnly, s); err == nil {
		return scanDate{s, time.Date(t.Year(), t.Month(), t.Day(), 12, 0, 0, 0, loc), "chosen with --at"}, nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return scanDate{}, fmt.Errorf("--at: %q is neither a date (2030-01-31) nor RFC 3339 (2030-01-31T12:00:00Z)", s)
	}
	return scanDate{s, t, "chosen with --at"}, nil
}

// parseWithin returns the time that is s, such as 2y, 18m or 90d, after now.
func parseWithin(s string, now time.Time) (time.Time, error) {
	if len(s) > 1 {
		if n, err := strconv.Atoi(s[:len(s)-1]); err == nil && n > 0 && n < 100_000 {
			switch s[len(s)-1] {
			case 'y':
				return now.AddDate(n, 0, 0), nil
			case 'm':
				return now.AddDate(0, n, 0), nil
			case 'd':
				return now.AddDate(0, 0, n), nil
			}
		}
	}
	return time.Time{}, fmt.Errorf("--within=%s is not a number of years, months or days, such as 2y, 18m or 90d", s)
}
