package ibgo

// Tests for bracket orders: the order ids of the legs, per-leg risk checks
// before anything is sent, and rollback when a leg fails.

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kevinzhao-dev/go-ib-async/contract"
	"github.com/kevinzhao-dev/go-ib-async/internal/fakegw"
	"github.com/kevinzhao-dev/go-ib-async/order"
	"github.com/kevinzhao-dev/go-ib-async/protocol"
	"github.com/kevinzhao-dev/go-ib-async/risk"
)

func TestBracketWithExplicitParentID(t *testing.T) {
	srv := startFake(t)
	ib := connectFake(t, srv)
	con := aaplE2E()
	first, err := ib.PlaceOrder(con, order.LimitOrder("BUY", 1, 90))
	if err != nil {
		t.Fatal(err)
	}
	roundTrip(t, ib)
	b, err := order.NewBracket("BUY", 2, 100, 105, 95)
	if err != nil {
		t.Fatal(err)
	}
	b.Parent.OrderID = first.Order.OrderID + 1
	if _, err := ib.PlaceBracketOrder(con, b); err != nil {
		t.Fatal(err)
	}
	roundTrip(t, ib)
	if b.TakeProfit.OrderID <= b.Parent.OrderID || b.StopLoss.OrderID <= b.TakeProfit.OrderID {
		t.Fatalf("bracket order IDs in transmission order: %d, %d, %d", b.Parent.OrderID, b.TakeProfit.OrderID, b.StopLoss.OrderID)
	}
	for _, leg := range b.Orders() {
		if o, ok := srv.Order(e2eClientID, leg.OrderID); !ok || o.Action != leg.Action || o.ParentID != leg.ParentID {
			t.Fatalf("broker order %d: %+v", leg.OrderID, o)
		}
	}
}

func TestBracketConflictingIDsSendNothing(t *testing.T) {
	for _, tc := range []struct {
		name       string
		stopID     int64
		stopClient int64
	}{
		{"duplicate", 2001, 0},
		{"decreasing", 1999, 0},
		{"foreign stop", 2002, 12},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := startFake(t)
			ib := connectFake(t, srv)
			b, err := order.NewBracket("SELL", 2, 100, 95, 105)
			if err != nil {
				t.Fatal(err)
			}
			b.Parent.OrderID, b.TakeProfit.OrderID = 2000, 2001
			b.StopLoss.OrderID, b.StopLoss.ClientID = tc.stopID, tc.stopClient
			_, err = ib.PlaceBracketOrder(aaplE2E(), b)
			roundTrip(t, ib)
			if n := srv.Received(protocol.MsgPlaceOrder); err == nil || n != 0 || len(ib.Trades()) != 0 {
				t.Fatalf("conflicting bracket: err %v, %d placements, %d local trades", err, n, len(ib.Trades()))
			}
		})
	}
}

// A leg that reuses the ID of an existing order would be sent as a
// modification of that order, which the risk manager checked as a new leg.
func TestBracketLegWithExistingOrderID(t *testing.T) {
	const existingID = 3000
	for _, tc := range []struct {
		name   string
		ids    [3]int64
		filled bool
	}{
		{"parent", [3]int64{existingID, 3005, 3006}, false},
		{"take-profit", [3]int64{2990, existingID, 3006}, false},
		{"stop-loss", [3]int64{2990, 2995, existingID}, false},
		// Before the check, the parent and take-profit were sent and then cancelled.
		{"stop-loss", [3]int64{2990, 2995, existingID}, true},
	} {
		t.Run(fmt.Sprintf("%s/filled=%v", tc.name, tc.filled), func(t *testing.T) {
			srv := startFake(t)
			ib := connectFake(t, srv)
			con := aaplE2E()
			existing := order.LimitOrder("BUY", 1, 90)
			existing.OrderID = existingID
			if _, err := ib.PlaceOrder(con, existing); err != nil {
				t.Fatal(err)
			}
			roundTrip(t, ib)
			if tc.filled {
				if err := srv.Fill(e2eClientID, existingID, 1, 90); err != nil {
					t.Fatal(err)
				}
				roundTrip(t, ib)
			}
			b, err := order.NewBracket("SELL", 5, 100, 95, 105)
			if err != nil {
				t.Fatal(err)
			}
			b.Parent.OrderID, b.TakeProfit.OrderID, b.StopLoss.OrderID = tc.ids[0], tc.ids[1], tc.ids[2]
			trades, err := ib.PlaceBracketOrder(con, b)
			roundTrip(t, ib)
			if err == nil || !strings.Contains(err.Error(), tc.name+" leg") || len(trades) != 0 {
				t.Fatalf("bracket reusing order %d: err %v, %d trades", existingID, err, len(trades))
			}
			if placed, cancels := srv.Received(protocol.MsgPlaceOrder), srv.Received(protocol.MsgCancelOrder); placed != 1 || cancels != 0 || len(ib.Trades()) != 1 {
				t.Fatalf("gateway received %d placements and %d cancels, %d local trades; want only the existing order", placed, cancels, len(ib.Trades()))
			}
			if o, ok := srv.Order(e2eClientID, existingID); !ok || o.Action != "BUY" || o.Qty != 1 || o.LmtPrice != 90 || o.ParentID != 0 {
				t.Fatalf("existing broker order changed: %+v", o)
			}
		})
	}
}

// injectOnSubmit is an OrderJournal that runs inject when the n-th order is
// recorded, before it is sent.
type injectOnSubmit struct {
	failOnNthJournal
	at     int
	inject func()
}

func (j *injectOnSubmit) RecordSubmit(*contract.Contract, *order.Order, bool) error {
	j.mu.Lock()
	j.n++
	n := j.n
	j.mu.Unlock()
	if n == j.at {
		j.inject()
	}
	return nil
}

// An openOrder for a leg's ID can arrive after PlaceBracketOrder checked
// the legs and before it sends that leg. The leg must not then go out as a
// modification of that order (with no risk check): the bracket fails and the
// legs already sent are cancelled.
func TestBracketLegIDTakenBeforeItIsSent(t *testing.T) {
	srv := startFake(t)
	ib := connectFake(t, srv)
	con := aaplE2E()
	b, err := order.NewBracket("SELL", 5, 100, 95, 105)
	if err != nil {
		t.Fatal(err)
	}
	b.Parent.OrderID, b.TakeProfit.OrderID, b.StopLoss.OrderID = 4000, 4001, 4002
	var perm int64
	ib.SetJournal(&injectOnSubmit{at: 1, inject: func() {
		// Another connection with this client id placed order 4001.
		perm = srv.AddOrder(fakegw.Order{
			ClientID: e2eClientID, OrderID: 4001,
			Contract: fakegw.Contract{ConID: con.ConID, Symbol: "AAPL", SecType: "STK", Exchange: "SMART", Currency: "USD"},
			Action:   "BUY", Qty: 1, OrderType: "LMT", LmtPrice: 90, TIF: "DAY", Account: srv.Account,
		})
		srv.NotifyOrder(perm)
		waitFor(t, "the openOrder for 4001", func() bool {
			for _, tr := range ib.Trades() {
				if tr.PermID() == perm {
					return true
				}
			}
			return false
		})
	}})
	trades, err := ib.PlaceBracketOrder(con, b)
	if err == nil || !strings.Contains(err.Error(), "take-profit leg") {
		t.Fatalf("err = %v, want the take-profit leg to fail", err)
	}
	roundTrip(t, ib)
	if o, ok := srv.Order(e2eClientID, 4001); !ok || o.PermID != perm || o.Action != "BUY" || o.Qty != 1 || o.LmtPrice != 90 || o.ParentID != 0 {
		t.Fatalf("order 4001 changed: %+v", o)
	}
	if len(trades) != 1 || trades[0].Order.OrderID != 4000 {
		t.Fatalf("trades = %v, want the parent only", trades)
	}
	waitFor(t, "the parent cancelled", func() bool { return srv.Received(protocol.MsgCancelOrder) == 1 })
}

// countingChecker is a PreTradeChecker without CheckBracketLeg.
type countingChecker struct{ n int }

func (c *countingChecker) CheckOrder(*contract.Contract, *order.Order, bool) error { c.n++; return nil }

// The open-order limit must count the legs of the bracket being checked.
func TestBracketCountsEarlierLegs(t *testing.T) {
	srv := startFake(t)
	ib := connectFake(t, srv)
	ib.SetRiskManager(risk.New(risk.Limits{MaxOpenOrders: 2}, ib))
	b, err := ib.BracketOrder("BUY", 1, 150, 160, 140)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ib.PlaceBracketOrder(aaplE2E(), b); err == nil {
		t.Fatal("a bracket needs 3 open-order slots, the limit is 2")
	} else if v, ok := risk.IsViolation(err); !ok || v.Rule != risk.RuleOpenOrders {
		t.Fatalf("err = %v", err)
	}
	if srv.Received(3) != 0 {
		t.Fatal("no leg may be sent")
	}

	// Checkers without CheckBracketLeg still see every leg.
	cc := &countingChecker{}
	ib.SetRiskManager(cc)
	b, _ = ib.BracketOrder("BUY", 1, 150, 160, 140)
	if _, err := ib.PlaceBracketOrder(aaplE2E(), b); err != nil || cc.n != 3 {
		t.Fatalf("err = %v, checks = %d", err, cc.n)
	}
}

func TestBracketRiskLimitsBeforeTransmission(t *testing.T) {
	for _, tc := range []struct {
		name   string
		limits risk.Limits
		rule   string
	}{
		{"three slots", risk.Limits{MaxOpenOrders: 3}, ""},
		{"two slots", risk.Limits{MaxOpenOrders: 2}, risk.RuleOpenOrders},
		{"two submissions", risk.Limits{MaxOrdersPerWindow: 2, OrderWindow: time.Hour, DuplicateWindow: time.Hour}, risk.RuleOrderRate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := startFake(t)
			ib := connectFake(t, srv)
			ib.SetRiskManager(risk.New(tc.limits, ib))
			b, err := ib.BracketOrder("BUY", 2, 100, 105, 95)
			if err != nil {
				t.Fatal(err)
			}
			con := aaplE2E()
			trades, err := ib.PlaceBracketOrder(con, b)
			roundTrip(t, ib)
			n := srv.Received(protocol.MsgPlaceOrder)
			if tc.rule == "" {
				if err != nil || n != 3 || len(trades) != 3 {
					t.Fatalf("accepted bracket: err %v, %d broker orders, %d trades", err, n, len(trades))
				}
				return
			}
			if v, ok := risk.IsViolation(err); !ok || v.Rule != tc.rule || n != 0 || len(ib.Trades()) != 0 {
				t.Fatalf("rejected bracket: err %v, %d broker orders, %d trades; want %s before every send", err, n, len(ib.Trades()), tc.rule)
			}
			// The rejected group didn't consume the duplicate or rate budget.
			if _, err := ib.PlaceOrder(con, order.LimitOrder("BUY", 2, 100)); err != nil {
				t.Fatalf("standalone parent after rejected bracket: %v", err)
			}
			roundTrip(t, ib)
			if n := srv.Received(protocol.MsgPlaceOrder); n != 1 {
				t.Fatalf("gateway received %d orders, want only the standalone parent", n)
			}
		})
	}
}

// A checker implementing only CheckOrder applies the same rule to each leg.
type noStopOrders struct{ base *risk.Manager }

func (m noStopOrders) CheckOrder(con *contract.Contract, ord *order.Order, modify bool) error {
	if ord.OrderType == "STP" {
		return &risk.Violation{Rule: "no_stop", Message: "stop orders disabled"}
	}
	return m.base.CheckOrder(con, ord, modify)
}

type twoLegLimit struct{ *risk.Manager }

func (m twoLegLimit) CheckBracketLeg(con *contract.Contract, ord *order.Order, acceptedLegs int) error {
	if acceptedLegs == 2 {
		return &risk.Violation{Rule: "two_legs", Message: "third bracket leg disabled"}
	}
	return m.Manager.CheckBracketLeg(con, ord, acceptedLegs)
}

func TestBracketHonorsCustomPerLegRisk(t *testing.T) {
	base := risk.New(risk.Limits{}, nil)
	for _, tc := range []struct {
		rule    string
		checker PreTradeChecker
	}{
		{"no_stop", noStopOrders{base}},
		{"two_legs", twoLegLimit{base}},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			srv := startFake(t)
			ib := connectFake(t, srv)
			ib.SetRiskManager(tc.checker)
			b, err := ib.BracketOrder("BUY", 1, 100, 105, 95)
			if err != nil {
				t.Fatal(err)
			}
			_, err = ib.PlaceBracketOrder(aaplE2E(), b)
			roundTrip(t, ib)
			if v, ok := risk.IsViolation(err); !ok || v.Rule != tc.rule || srv.Received(protocol.MsgPlaceOrder) != 0 {
				t.Fatalf("custom risk check: err %v, %d orders sent", err, srv.Received(protocol.MsgPlaceOrder))
			}
		})
	}
}

// failOnNthJournal is an OrderJournal whose failAt-th RecordSubmit fails.
type failOnNthJournal struct {
	mu        sync.Mutex
	n, failAt int
}

func (j *failOnNthJournal) RecordSubmit(*contract.Contract, *order.Order, bool) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.n++
	if j.n == j.failAt {
		return errors.New("disk full")
	}
	return nil
}
func (j *failOnNthJournal) RecordCancelRequest(*order.Trade) error { return nil }
func (j *failOnNthJournal) RecordStatus(*order.Trade) error        { return nil }
func (j *failOnNthJournal) RecordFill(*order.Trade, *order.Fill) error {
	return nil
}
func (j *failOnNthJournal) RecordCommission(*order.Trade, *order.Fill) error { return nil }
func (j *failOnNthJournal) RecordError(*order.Trade, int, string) error      { return nil }

func TestPlaceBracketRollsBackWhenALegFails(t *testing.T) {
	srv := startFake(t)
	ib := connectFake(t, srv)
	failing := &failOnNthJournal{failAt: 3} // parent and take-profit pass, stop-loss fails
	ib.SetJournal(failing)

	b, err := ib.BracketOrder("BUY", 1, 10, 11, 9)
	if err != nil {
		t.Fatal(err)
	}
	trades, err := ib.PlaceBracketOrder(aaplE2E(), b)
	if err == nil || len(trades) != 2 {
		t.Fatalf("trades=%d err=%v, want 2 sent legs and an error", len(trades), err)
	}
	for _, tr := range trades {
		if s := tr.Status(); s != order.StatusCancelled && s != order.StatusPendingCancel {
			t.Fatalf("sent leg not rolled back: %s", s)
		}
	}
	waitFor(t, "cancels sent", func() bool { return srv.Received(4) == 2 })
}
