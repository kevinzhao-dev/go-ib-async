package main

import (
	"testing"
	"time"

	"github.com/kevinzhao-dev/go-ib-async/internal/usequity"
)

func TestUSSession(t *testing.T) {
	ny := usequity.NewYork()
	for _, c := range []struct {
		at   time.Time
		want string
	}{
		// Before the 23x5 cut-over (2026-12-06 02:00 ET).
		{time.Date(2026, 12, 1, 3, 0, 0, 0, ny), "overnight session"},
		{time.Date(2026, 12, 1, 5, 0, 0, 0, ny), "pre-market"},
		{time.Date(2026, 12, 1, 20, 30, 0, 0, ny), "overnight session"},
		{time.Date(2026, 12, 4, 20, 0, 0, 0, ny), "weekend"},            // Friday evening
		{time.Date(2026, 11, 29, 19, 59, 0, 0, ny), "weekend"},          // Sunday
		{time.Date(2026, 11, 29, 20, 0, 0, 0, ny), "overnight session"}, // OVERNIGHT opened the week
		// From the cut-over on.
		{time.Date(2026, 12, 6, 19, 59, 0, 0, ny), "weekend"}, // Sunday
		{time.Date(2026, 12, 6, 20, 30, 0, 0, ny), "weekend"}, // no EARLY hour before the week opens
		{time.Date(2026, 12, 13, 20, 59, 0, 0, ny), "weekend"},
		{time.Date(2026, 12, 6, 21, 0, 0, 0, ny), "overnight session (outside RTH)"},
		{time.Date(2026, 12, 7, 3, 59, 0, 0, ny), "overnight session (outside RTH)"},
		{time.Date(2026, 12, 7, 4, 0, 0, 0, ny), "pre-market"},
		{time.Date(2026, 12, 7, 9, 30, 0, 0, ny), "regular session"},
		{time.Date(2026, 12, 7, 16, 0, 0, 0, ny), "after hours"},
		{time.Date(2026, 12, 7, 20, 0, 0, 0, ny), "EARLY session (exchanges paused)"},
		{time.Date(2026, 12, 7, 21, 0, 0, 0, ny), "overnight session (outside RTH)"},
		{time.Date(2026, 12, 11, 20, 0, 0, 0, ny), "weekend"}, // Friday evening
		{time.Date(2026, 12, 12, 12, 0, 0, 0, ny), "weekend"},
	} {
		if got := usSession(c.at); got != c.want {
			t.Errorf("usSession(%s) = %q, want %q", c.at.Format("Mon 2006-01-02 15:04 MST"), got, c.want)
		}
	}
}
