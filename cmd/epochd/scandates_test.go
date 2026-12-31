package main

import (
	"slices"
	"testing"
	"time"
	_ "time/tzdata"
)

func datesByName(t *testing.T, now time.Time) map[string]time.Time {
	t.Helper()
	got := map[string]time.Time{}
	for _, d := range scanDates(now) {
		if !d.Time.After(now) {
			t.Errorf("from %v: %s is %v, not in the future", now, d.Name, d.Time)
		}
		got[d.Name] = d.Time
	}
	return got
}

func TestScanDates(t *testing.T) {
	london, err := time.LoadLocation("Europe/London")
	if err != nil {
		t.Fatal(err)
	}
	got := datesByName(t, time.Date(2026, 12, 23, 10, 0, 0, 0, london))
	for name, want := range map[string]string{
		"month-end":      "2026-12-31T12:00:00Z",
		"new-year-eve":   "2026-12-31T23:59:55Z",
		"new-year":       "2027-01-01T12:00:00Z",
		"leap-day":       "2028-02-29T12:00:00Z",
		"clocks-forward": "2027-03-28T12:00:00+01:00",
		"clocks-back":    "2027-10-31T12:00:00Z",
		"in-1-year":      "2027-12-24T10:00:00Z",
		"year-2038":      "2038-01-20T12:00:00Z",
	} {
		if s := got[name].Format(time.RFC3339); s != want {
			t.Errorf("%s = %s, want %s", name, s, want)
		}
	}
}

// Every day for several years, so that no starting date gives a wrong or past one.
func TestScanDatesFromAnyDay(t *testing.T) {
	for d := range 5 * 366 {
		now := time.Date(2026, 1, 1, 13, 0, 0, 0, time.UTC).AddDate(0, 0, d)
		got := datesByName(t, now)
		if got["month-end"].Day() != 31 || got["month-end"].Sub(now) > 62*24*time.Hour {
			t.Fatalf("from %v: month-end = %v", now, got["month-end"])
		}
		if l := got["leap-day"]; l.Month() != time.February || l.Day() != 29 {
			t.Fatalf("from %v: leap-day = %v", now, l)
		}
		if _, ok := got["clocks-back"]; ok {
			t.Fatal("UTC has no clock changes")
		}
	}
}

func TestPickAndParseDates(t *testing.T) {
	dates := scanDates(time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC))
	got, err := pickDates(dates, "year-2038, leap-day")
	if err != nil || !slices.EqualFunc(got, []string{"leap-day", "year-2038"}, func(d scanDate, n string) bool { return d.Name == n }) {
		t.Errorf("pickDates = %v, %v", got, err)
	}
	if _, err := pickDates(dates, "leapday"); err == nil {
		t.Error("an unknown name must be an error")
	}
	if d, err := parseScanDate("2030-01-31", time.UTC); err != nil || d.Time.Format(time.RFC3339) != "2030-01-31T12:00:00Z" {
		t.Errorf("parseScanDate = %v, %v", d, err)
	}
	if _, err := parseScanDate("31/01/2030", time.UTC); err == nil {
		t.Error("an unreadable date must be an error")
	}
}

func TestScanDateAtLocalNoon(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	for _, date := range []string{"2030-03-10", "2030-11-03"} {
		d, err := parseScanDate(date, loc)
		if err != nil {
			t.Fatal(err)
		}
		if got := d.Time.In(loc).Format(time.DateTime); got != date+" 12:00:00" {
			t.Errorf("%s: got %s, want local noon", date, got)
		}
	}
}

func TestScanDatesAtYearEnd(t *testing.T) {
	now := time.Date(2030, 12, 31, 23, 59, 55, 0, time.UTC)
	got := datesByName(t, now)
	if !got["new-year-eve"].Equal(now.AddDate(1, 0, 0)) || !got["new-year"].Equal(time.Date(2031, 1, 1, 12, 0, 0, 0, time.UTC)) {
		t.Errorf("unexpected New Year dates: %v", got)
	}
}
