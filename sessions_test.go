package ibgo

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kevinzhao-dev/go-ib-async/contract"
	"github.com/kevinzhao-dev/go-ib-async/order"
	"github.com/kevinzhao-dev/go-ib-async/protocol"
)

func TestCheckSessionRouting(t *testing.T) {
	before := OvernightRetired.Add(-time.Minute)
	after := OvernightRetired
	stk := func(exchange string) *contract.Contract {
		return &contract.Contract{Symbol: "AAPL", SecType: "STK", Exchange: exchange, Currency: "USD"}
	}
	lmt := func(tif string, outsideRTH bool) *order.Order {
		o := order.LimitOrder("BUY", 10, 150)
		o.TIF = tif
		o.OutsideRTH = outsideRTH
		return o
	}
	bag := &contract.Contract{Symbol: "AAPL", SecType: "BAG", Exchange: "SMART", Currency: "USD",
		ComboLegs: []contract.ComboLeg{{ConID: 1, Exchange: "SMART"}, {ConID: 2, Exchange: "OVERNIGHT"}}}

	for _, c := range []struct {
		name    string
		now     time.Time
		con     *contract.Contract
		ord     *order.Order
		wantErr string
	}{
		{"SMART outside RTH", after, stk("SMART"), lmt("GTC", true), ""},
		{"OVERNIGHT before the cut-over", before, stk("OVERNIGHT"), lmt("DAY", false), ""},
		{"OVT before the cut-over", before, stk("OVERNIGHT"), lmt("OVT", false), ""},
		{"OVERNIGHT after the cut-over", after, stk("OVERNIGHT"), lmt("DAY", false), "retired the OVERNIGHT exchange"},
		{"overnight in lower case", after, stk("overnight"), lmt("DAY", false), "retired the OVERNIGHT exchange"},
		{"OVERNIGHT combo leg", after, bag, lmt("DAY", false), "retired the OVERNIGHT exchange"},
		{"OND after the cut-over", after, stk("SMART"), lmt("OND", false), "time in force OND"},
		{"ovt after the cut-over", after, stk("SMART"), lmt("ovt", false), "time in force OVT"},
		{"EARLY", after, stk("EARLY"), lmt("DAY", false), ""},
		{"EARLY outside RTH", after, stk("EARLY"), lmt("DAY", true), "EARLY exchange must not set OutsideRTH"},
		{"EARLY outside RTH before the cut-over", before, stk("EARLY"), lmt("DAY", true), "EARLY exchange must not set OutsideRTH"},
		{"nil contract", after, nil, lmt("DAY", true), ""},
	} {
		err := CheckSessionRouting(c.now, c.con, c.ord)
		switch {
		case c.wantErr == "" && err != nil:
			t.Errorf("%s: unexpected error %v", c.name, err)
		case c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)):
			t.Errorf("%s: err = %v, want %q", c.name, err, c.wantErr)
		case c.wantErr != "" && !errors.Is(err, ErrSessionRouting):
			t.Errorf("%s: %v does not wrap ErrSessionRouting", c.name, err)
		}
	}
}

// The order calls refuse a routing CheckSessionRouting rejects before
// anything reaches TWS or the trade table. EARLY with OutsideRTH is refused
// whatever the date, so the test does not depend on the clock.
func TestOrderCallsApplySessionRouting(t *testing.T) {
	srv := startFake(t)
	ib := connectFake(t, srv)
	early := aaplE2E()
	early.Exchange = "EARLY"

	o := order.LimitOrder("BUY", 10, 150)
	o.OutsideRTH = true
	if _, err := ib.PlaceOrder(early, o); !errors.Is(err, ErrSessionRouting) {
		t.Fatalf("PlaceOrder: %v", err)
	}
	if o.OrderID != 0 {
		t.Errorf("a refused order must not take an order id, got %d", o.OrderID)
	}
	if _, err := ib.WhatIfOrder(ctx5s(t), early, o); !errors.Is(err, ErrSessionRouting) {
		t.Fatalf("WhatIfOrder: %v", err)
	}

	b, err := order.NewBracket("BUY", 10, 150, 160, 145)
	if err != nil {
		t.Fatal(err)
	}
	b.StopLoss.OutsideRTH = true
	if _, err := ib.PlaceBracketOrder(early, b); !errors.Is(err, ErrSessionRouting) || !strings.Contains(err.Error(), "stop-loss leg") {
		t.Fatalf("PlaceBracketOrder: %v", err)
	}
	if b.Parent.OrderID != 0 {
		t.Errorf("a refused bracket must not take order ids, got parent %d", b.Parent.OrderID)
	}

	if n := srv.Received(protocol.MsgPlaceOrder); n != 0 {
		t.Errorf("TWS received %d placeOrder messages", n)
	}
	if n := len(ib.Trades()); n != 0 {
		t.Errorf("%d trades created", n)
	}

	// The same order without OutsideRTH goes through.
	o.OutsideRTH = false
	if _, err := ib.PlaceOrder(early, o); err != nil {
		t.Fatalf("PlaceOrder without OutsideRTH: %v", err)
	}
}
