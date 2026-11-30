package usequity

import (
	"testing"
	"time"
)

func TestTradeDate(t *testing.T) {
	ny := NewYork()
	taipei := time.FixedZone("CST", 8*3600)
	for _, c := range []struct {
		at   time.Time
		want string
	}{
		{time.Date(2026, 12, 7, 19, 59, 59, 0, ny), "2026-12-07"},
		{time.Date(2026, 12, 7, 20, 0, 0, 0, ny), "2026-12-08"}, // EARLY belongs to the next day
		{time.Date(2026, 12, 7, 21, 30, 0, 0, ny), "2026-12-08"},
		{time.Date(2026, 12, 8, 3, 0, 0, 0, ny), "2026-12-08"},
		{time.Date(2026, 12, 8, 9, 30, 0, 0, ny), "2026-12-08"},
		{time.Date(2026, 12, 11, 19, 59, 0, 0, ny), "2026-12-11"},      // Friday
		{time.Date(2026, 12, 11, 20, 0, 0, 0, ny), "2026-12-14"},       // Friday evening counts to Monday
		{time.Date(2026, 12, 12, 12, 0, 0, 0, ny), "2026-12-14"},       // Saturday
		{time.Date(2026, 12, 13, 21, 0, 0, 0, ny), "2026-12-14"},       // Sunday's overnight session
		{time.Date(2026, 7, 15, 23, 59, 0, 0, time.UTC), "2026-07-15"}, // 19:59 EDT
		{time.Date(2026, 7, 16, 0, 0, 0, 0, time.UTC), "2026-07-16"},   // 20:00 EDT
		{time.Date(2026, 12, 8, 0, 59, 0, 0, time.UTC), "2026-12-07"},  // 19:59 EST
		{time.Date(2026, 12, 8, 1, 0, 0, 0, time.UTC), "2026-12-08"},   // 20:00 EST
		// A host east of New York sees the trade date change mid-morning,
		// not at its own midnight.
		{time.Date(2026, 12, 8, 8, 59, 0, 0, taipei), "2026-12-07"},
		{time.Date(2026, 12, 8, 9, 0, 0, 0, taipei), "2026-12-08"},
		// Daylight saving changes (2026-03-08, 2026-11-01) keep 20:00 local.
		{time.Date(2026, 3, 9, 0, 30, 0, 0, time.UTC), "2026-03-09"},  // Sun 20:30 EDT
		{time.Date(2026, 11, 2, 0, 30, 0, 0, time.UTC), "2026-11-02"}, // Sun 19:30 EST, a Sunday: Monday
		{time.Date(2026, 11, 3, 0, 59, 0, 0, time.UTC), "2026-11-02"}, // Mon 19:59 EST
	} {
		if got := TradeDate(c.at); got != c.want {
			t.Errorf("TradeDate(%s) = %s, want %s", c.at.Format(time.RFC3339), got, c.want)
		}
	}
}

func TestOvernightRetired(t *testing.T) {
	if want := time.Date(2026, 12, 6, 7, 0, 0, 0, time.UTC); !OvernightRetired.Equal(want) {
		t.Fatalf("OvernightRetired = %s, want %s", OvernightRetired.UTC(), want)
	}
}
