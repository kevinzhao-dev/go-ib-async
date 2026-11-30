package ibgo

import (
	"fmt"
	"strings"
	"time"

	"github.com/kevinzhao-dev/go-ib-async/contract"
	"github.com/kevinzhao-dev/go-ib-async/internal/usequity"
	"github.com/kevinzhao-dev/go-ib-async/order"
)

// OvernightRetired is when IBKR retired the OVERNIGHT exchange: 02:00
// New York time on 2026-12-06, the start of the US equity 23x5 schedule.
// From then on CheckSessionRouting refuses orders for it.
var OvernightRetired = usequity.OvernightRetired

// CheckSessionRouting reports orders whose routing IBKR's US equity 23x5
// schedule (from 2026-12-06) changed under this client:
//
//   - The OVERNIGHT exchange, and the OVT and OND time in force, from
//     OvernightRetired on. IBKR does not reject such an order from a client
//     on this protocol version (API 10.52.01 and below): it redirects it to
//     EARLY, which trades 20:00-21:00 New York time only, so an order meant
//     for the overnight session would wait for the next evening. Route
//     overnight orders to SMART with OutsideRTH instead, which from
//     2026-12-06 covers 21:00 ET the evening before through 20:00 ET.
//   - The EARLY exchange with OutsideRTH set, which IBKR says EARLY orders
//     must not have.
//
// The error wraps ErrSessionRouting. PlaceOrder, PlaceBracketOrder and
// WhatIfOrder run this check with the current time before sending
// anything; it is exported so that callers can check earlier, e.g. before
// asking a user to confirm an order.
func CheckSessionRouting(now time.Time, con *contract.Contract, ord *order.Order) error {
	if con == nil || ord == nil {
		return nil
	}
	retired := !now.Before(OvernightRetired)
	exchanges := []string{con.Exchange}
	for _, leg := range con.ComboLegs {
		exchanges = append(exchanges, leg.Exchange)
	}
	for _, ex := range exchanges {
		switch {
		case retired && strings.EqualFold(ex, "OVERNIGHT"):
			return fmt.Errorf("%w: IBKR retired the OVERNIGHT exchange at %s and redirects such orders to EARLY (20:00-21:00 ET only); use SMART with OutsideRTH for the overnight session",
				ErrSessionRouting, OvernightRetired.Format("2006-01-02 15:04 MST"))
		case ord.OutsideRTH && strings.EqualFold(ex, "EARLY"):
			return fmt.Errorf("%w: orders for the EARLY exchange must not set OutsideRTH", ErrSessionRouting)
		}
	}
	if tif := strings.ToUpper(ord.TIF); retired && (tif == "OVT" || tif == "OND") {
		return fmt.Errorf("%w: time in force %s went away with the OVERNIGHT exchange at %s",
			ErrSessionRouting, tif, OvernightRetired.Format("2006-01-02 15:04 MST"))
	}
	return nil
}
