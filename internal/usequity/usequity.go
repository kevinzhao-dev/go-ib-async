// Package usequity holds the US equity session facts shared by the order
// routing check, the risk manager's daily loss limit and the diagnostics:
// the New York clock, the trade date and IBKR's 23x5 cut-over of 2026-12-06.
package usequity

import (
	"time"
	_ "time/tzdata" // the trade-date boundary must not depend on the host's zoneinfo
)

var newYork = mustLoad("America/New_York")

func mustLoad(name string) *time.Location {
	loc, err := time.LoadLocation(name)
	if err != nil {
		panic("usequity: " + err.Error()) // unreachable: time/tzdata is embedded
	}
	return loc
}

// NewYork returns the America/New_York location.
func NewYork() *time.Location { return newYork }

// OvernightRetired is when IBKR retired the OVERNIGHT exchange (02:00 ET,
// 2026-12-06), ahead of the exchanges' 23x5 schedule. Resting OVERNIGHT
// orders are cancelled then, and the OVT and OND time-in-force values go
// with it. IBKR redirects OVERNIGHT orders from API clients of 10.52.01 and
// below to EARLY (20:00-21:00 ET only) instead of rejecting them.
var OvernightRetired = time.Date(2026, 12, 6, 2, 0, 0, 0, newYork)

// TradeDate returns the US equity trade date that t falls in, as
// YYYY-MM-DD: the New York calendar date, the next day from 20:00 ET (IBKR
// books trades from 20:00 ET to the next trade date, and under 23x5 the
// exchanges' trading day opens at 21:00 ET the evening before), and the
// following Monday for a Saturday or Sunday. Exchange holidays are not
// considered.
func TradeDate(t time.Time) string {
	ny := t.In(newYork)
	d := time.Date(ny.Year(), ny.Month(), ny.Day(), 0, 0, 0, 0, newYork)
	if ny.Hour() >= 20 {
		d = d.AddDate(0, 0, 1)
	}
	switch d.Weekday() {
	case time.Saturday:
		d = d.AddDate(0, 0, 2)
	case time.Sunday:
		d = d.AddDate(0, 0, 1)
	}
	return d.Format("2006-01-02")
}
