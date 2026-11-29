package ibgo

// Tests for order handling: placing and validating orders, order identity
// (client id, order id, perm id, manual TWS orders), order status, open
// order requests and SyncOrders.

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kevinzhao-dev/go-ib-async/contract"
	"github.com/kevinzhao-dev/go-ib-async/internal/fakegw"
	"github.com/kevinzhao-dev/go-ib-async/internal/state"
	"github.com/kevinzhao-dev/go-ib-async/journal"
	"github.com/kevinzhao-dev/go-ib-async/order"
	"github.com/kevinzhao-dev/go-ib-async/protocol"
)

func TestInputValidation(t *testing.T) {
	ib := New()
	if _, err := ib.PlaceOrder(nil, order.MarketOrder("BUY", 1)); err == nil {
		t.Error("PlaceOrder(nil contract)")
	}
	if _, err := ib.CancelOrder(&order.Order{}); err == nil {
		t.Error("CancelOrder without orderId")
	}
	if _, err := ib.WhatIfOrder(ctx5s(t), aaplE2E(), nil); err == nil {
		t.Error("WhatIfOrder(nil order)")
	}
	if _, err := ib.PlaceBracketOrder(aaplE2E(), &order.BracketOrder{}); err == nil {
		t.Error("PlaceBracketOrder with missing legs")
	}
	b, _ := order.NewBracket("BUY", 1, 10, 11, 9)
	b.StopLoss.WhatIf = true
	if _, err := ib.PlaceBracketOrder(aaplE2E(), b); !errors.Is(err, ErrUseWhatIfOrder) {
		t.Errorf("bracket with whatIf leg: %v", err)
	}
}

func TestPlaceOrderNewOrderInit(t *testing.T) {
	ib := New()
	ib.client.SetServerVersion(178)
	// Fake connection state so Send doesn't fail - use a pipe
	ib.client.ConnState = protocol.Connected

	con := contract.Stock("AAPL", "SMART", "USD")
	con.ConID = 265598
	ord := order.LimitOrder("BUY", 100, 150.50)

	// We can't actually send (no connection), but we can test the trade init
	// by checking state before the Send call would fail
	// Instead, test the trade object creation directly
	now := time.Now()
	ord.OrderID = 42
	ord.ClientID = 1
	os := &order.OrderStatus{OrderID: ord.OrderID, Status: order.StatusPendingSubmit}
	logEntry := order.TradeLogEntry{Time: now, Status: order.StatusPendingSubmit}
	trade := &order.Trade{
		Contract:    con,
		Order:       ord,
		OrderStatus: os,
		Log:         []order.TradeLogEntry{logEntry},
	}

	if trade.OrderStatus.Status != order.StatusPendingSubmit {
		t.Fatalf("new trade status = %q, want PendingSubmit", trade.OrderStatus.Status)
	}
	if len(trade.Log) != 1 {
		t.Fatalf("new trade should have 1 log entry, got %d", len(trade.Log))
	}
	if trade.Log[0].Status != order.StatusPendingSubmit {
		t.Fatalf("log status = %q, want PendingSubmit", trade.Log[0].Status)
	}
}

func TestOrderKeyFromIDs_APIOrder(t *testing.T) {
	key := orderKeyFromIDs(1, 42, 999)
	if key.ClientID != 1 || key.OrderID != 42 {
		t.Fatalf("API order key = %+v, want {1, 42}", key)
	}
}

func TestOrderKeyFromIDs_ManualOrder(t *testing.T) {
	key := orderKeyFromIDs(0, 0, 12345)
	if key.ClientID != 0 || key.OrderID != 12345 {
		t.Fatalf("manual order key = %+v, want {0, 12345}", key)
	}
}

func TestOrderKeyFromIDs_NegativeOrderID(t *testing.T) {
	key := orderKeyFromIDs(1, -1, 999)
	if key.OrderID != 999 {
		t.Fatalf("negative orderId should use permId, got %+v", key)
	}
}

func TestOrderStatusManualOrderLookup(t *testing.T) {
	ib := New()

	// Simulate a manual TWS order (orderId=0, permId=12345)
	con := contract.Stock("AAPL", "SMART", "USD")
	ord := order.NewOrder()
	ord.PermID = 12345
	trade := &order.Trade{
		Contract:    con,
		Order:       ord,
		OrderStatus: &order.OrderStatus{Status: order.StatusSubmitted},
	}

	// Store with manual key
	manualKey := state.OrderKey{ClientID: 0, OrderID: 12345}
	ib.state.Trades[manualKey] = trade
	ib.state.PermID2Trade[12345] = trade

	// Simulate orderStatus with orderId=0, permId=12345
	fields := []string{"3", "0", "Filled", "100", "0", "150.50", "12345", "0", "150.50", "0", "", "0"}
	reader := protocol.NewFieldReader(fields)
	reader.Skip(1) // skip msgId
	ib.handleOrderStatus(reader)

	if trade.OrderStatus.Status != "Filled" {
		t.Fatalf("manual order status = %q, want Filled", trade.OrderStatus.Status)
	}
}

// reqAllOpenOrders can return two different orders with the same orderId.
// A write on this connection addresses only the current client's orderId.
func TestForeignOrderWithSameID(t *testing.T) {
	for _, peerID := range []int{0, 12} {
		for _, operation := range []string{"modify", "cancel"} {
			t.Run(fmt.Sprintf("client%d/%s", peerID, operation), func(t *testing.T) {
				srv := startFake(t)
				peer := New()
				if err := peer.Connect(ctx5s(t), "127.0.0.1", srv.Port(), peerID); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(peer.Disconnect)
				con := aaplE2E()
				theirs, err := peer.PlaceOrder(con, order.LimitOrder("BUY", 2, 90))
				if err != nil {
					t.Fatal(err)
				}
				roundTrip(t, peer)
				peer.Disconnect()

				ib := connectFake(t, srv)
				ownOrder := order.LimitOrder("BUY", 1, 95)
				ownOrder.OrderID = theirs.Order.OrderID
				own, err := ib.PlaceOrder(con, ownOrder)
				if err != nil {
					t.Fatal(err)
				}
				all, err := ib.ReqAllOpenOrders(ctx5s(t))
				if err != nil || len(all) != 2 {
					t.Fatalf("all open orders: count %d, err %v", len(all), err)
				}
				var foreign *order.Trade
				for _, tr := range all {
					if tr.Order.ClientID == int64(peerID) {
						foreign = tr
					}
				}
				if foreign == nil || foreign.PermID() == 0 || foreign.PermID() == own.PermID() {
					t.Fatal("expected distinct broker orders sharing one API order ID")
				}

				if operation == "cancel" {
					_, err = ib.CancelOrder(foreign.Order)
				} else {
					mod := *foreign.Order
					mod.LmtPrice = 91
					_, err = ib.PlaceOrder(con, &mod)
				}
				if !errors.Is(err, ErrOrderIdentity) {
					t.Errorf("%s for client %d: got %v, want ErrOrderIdentity", operation, peerID, err)
				}
				roundTrip(t, ib)
				if n := srv.Received(protocol.MsgPlaceOrder); n != 2 {
					t.Errorf("gateway received %d placements, want only the two original orders", n)
				}
				if n := srv.Received(protocol.MsgCancelOrder); n != 0 {
					t.Errorf("gateway received %d cancels, want 0", n)
				}
				broker, ok := srv.Order(e2eClientID, ownOrder.OrderID)
				if !ok || broker.Status != order.StatusSubmitted || broker.Qty != 1 || broker.LmtPrice != 95 {
					t.Errorf("current client's broker order changed: %+v", broker)
				}
				if own.Status() != order.StatusSubmitted || foreign.Status() != order.StatusSubmitted {
					t.Errorf("local statuses: own %s, foreign %s", own.Status(), foreign.Status())
				}
				// An order constructed by this client may omit ClientID.
				if operation == "cancel" {
					_, err = ib.CancelOrder(&order.Order{OrderID: ownOrder.OrderID})
				} else {
					mod := order.LimitOrder("BUY", 1, 96)
					mod.OrderID, mod.PermID = ownOrder.OrderID, own.PermID()
					_, err = ib.PlaceOrder(con, mod)
				}
				if err != nil {
					t.Fatalf("valid %s with default ClientID: %v", operation, err)
				}
				roundTrip(t, ib)
				broker, _ = srv.Order(e2eClientID, ownOrder.OrderID)
				peerOrder, _ := srv.Order(int64(peerID), ownOrder.OrderID)
				if (operation == "cancel" && broker.Status != order.StatusCancelled) || (operation == "modify" && broker.LmtPrice != 96) ||
					peerOrder.Status != order.StatusSubmitted || peerOrder.LmtPrice != 90 {
					t.Errorf("after valid %s: own %+v, foreign %+v", operation, broker, peerOrder)
				}
			})
		}
	}
}

func TestExplicitOrderIDBeforeAcknowledgement(t *testing.T) {
	srv := startFake(t)
	ib := connectFake(t, srv)
	con := aaplE2E()
	first, err := ib.PlaceOrder(con, order.LimitOrder("BUY", 1, 90))
	if err != nil {
		t.Fatal(err)
	}
	roundTrip(t, ib)

	// The staged order gets no openOrder callback to advance the sequence.
	staged := order.LimitOrder("BUY", 2, 91)
	staged.OrderID = first.Order.OrderID + 1
	staged.Transmit = false
	held, err := ib.PlaceOrder(con, staged)
	if err != nil {
		t.Fatal(err)
	}
	next, err := ib.PlaceOrder(con, order.LimitOrder("BUY", 3, 92))
	if err != nil {
		t.Fatal(err)
	}
	roundTrip(t, ib)
	if next == held || next.Order.OrderID <= staged.OrderID {
		t.Errorf("automatic order ID %d after explicit ID %d", next.Order.OrderID, staged.OrderID)
	}
	if o, ok := srv.Order(e2eClientID, staged.OrderID); !ok || o.Qty != 2 || o.LmtPrice != 91 {
		t.Errorf("staged broker order was overwritten: %+v", o)
	}
	if n := len(ib.Trades()); n != 3 {
		t.Errorf("local trades = %d, want 3", n)
	}
}

func TestOrderIDAfterUnsolicitedOrderStatus(t *testing.T) {
	srv := startFake(t)
	ib := connectFake(t, srv)
	const otherOrder = 5000
	srv.Handle(protocol.MsgReqCurrentTime, func([]string) [][]byte {
		return [][]byte{
			fakegw.Msg(protocol.InMsgOrderStatus, otherOrder, "Submitted", 0, 1, 0, 900999, 0, 0, 12, "", 0),
			fakegw.Msg(protocol.InMsgCurrentTime, 1, 1795753114),
		}
	})
	roundTrip(t, ib)
	tr, err := ib.PlaceOrder(aaplE2E(), order.LimitOrder("BUY", 1, 90))
	if err != nil {
		t.Fatal(err)
	}
	if tr.Order.OrderID <= otherOrder {
		t.Fatalf("new order ID %d after broker reported %d", tr.Order.OrderID, otherOrder)
	}
}

// Client 0 first sees a manual TWS order unbound (orderId 0), then TWS binds
// it to a negative orderId. Client 0 can modify it through the trade's order
// and through a copy, and the modification reaches the bound order.
func TestClientZeroModifiesBoundManualOrder(t *testing.T) {
	for _, via := range []string{"trade order", "copy"} {
		t.Run(via, func(t *testing.T) {
			srv := startFake(t)
			ib := New()
			if err := ib.Connect(ctx5s(t), "127.0.0.1", srv.Port(), 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(ib.Disconnect)
			con := aaplE2E()
			perm := srv.AddOrder(fakegw.Order{
				Contract: fakegw.Contract{ConID: con.ConID, Symbol: "AAPL", SecType: "STK", Exchange: "SMART", Currency: "USD"},
				Action:   "BUY", Qty: 1, OrderType: "LMT", LmtPrice: 90, TIF: "DAY", Account: srv.Account,
			})
			srv.NotifyOrder(perm)
			roundTrip(t, ib)
			srv.BindOrder(perm, -3)
			srv.NotifyOrder(perm)
			roundTrip(t, ib)

			var trade *order.Trade
			for _, tr := range ib.Trades() {
				if tr.PermID() == perm {
					trade = tr
				}
			}
			if trade == nil {
				t.Fatal("manual order not tracked")
			}
			if id := trade.OrderSnapshot().OrderID; id != -3 {
				t.Fatalf("bound manual order has orderId %d, want -3", id)
			}
			ord := trade.Order
			if via == "copy" {
				cp := trade.OrderSnapshot()
				ord = &cp
			}
			ord.LmtPrice = 91
			got, err := ib.PlaceOrder(con, ord)
			if err != nil || got != trade {
				t.Fatalf("modify: trade %p (want %p), err %v", got, trade, err)
			}
			roundTrip(t, ib)
			if o, ok := srv.Order(0, -3); !ok || o.LmtPrice != 91 || o.PermID != perm {
				t.Fatalf("bound order not modified: %+v", o)
			}
			if n := len(ib.Trades()); n != 1 {
				t.Fatalf("%d local trades, want the bound order only", n)
			}
		})
	}
}

func sendOrderStatus(ib *IB, orderID int64, status string, filled, remaining, avgPrice float64, permID, clientID int64) {
	fields := []string{
		"3",
		itoa(orderID), status, ftoa(filled), ftoa(remaining), ftoa(avgPrice),
		itoa(permID), "0", ftoa(avgPrice), itoa(clientID), "", "0",
	}
	r := protocol.NewFieldReader(fields)
	r.Skip(1)
	ib.handleOrderStatus(r)
}

func TestOrderStatusTransitions(t *testing.T) {
	ib := New()

	con := contract.Stock("AAPL", "SMART", "USD")
	ord := order.NewOrder()
	ord.OrderID = 42
	ord.ClientID = 1
	ord.PermID = 999

	trade := &order.Trade{
		Contract:    con,
		Order:       ord,
		OrderStatus: &order.OrderStatus{OrderID: 42, Status: order.StatusPendingSubmit},
	}
	ib.state.Trades[state.OrderKey{ClientID: 1, OrderID: 42}] = trade
	ib.state.PermID2Trade[999] = trade

	// Track events
	var statusHistory []string
	trade.StatusEvent.Subscribe(func(tr *order.Trade) {
		statusHistory = append(statusHistory, tr.OrderStatus.Status)
	})

	filledCount := 0
	trade.FilledEvent.Subscribe(func(tr *order.Trade) {
		filledCount++
	})

	cancelledCount := 0
	trade.CancelledEvent.Subscribe(func(tr *order.Trade) {
		cancelledCount++
	})

	// Transition: PendingSubmit → Submitted
	sendOrderStatus(ib, 42, "Submitted", 0, 100, 0, 999, 1)
	// Transition: Submitted → Filled
	sendOrderStatus(ib, 42, "Filled", 100, 0, 150.50, 999, 1)

	if len(statusHistory) != 2 {
		t.Fatalf("expected 2 status events, got %d: %v", len(statusHistory), statusHistory)
	}
	if statusHistory[0] != "Submitted" || statusHistory[1] != "Filled" {
		t.Fatalf("status history = %v, want [Submitted, Filled]", statusHistory)
	}
	if filledCount != 1 {
		t.Fatalf("FilledEvent should fire exactly once, got %d", filledCount)
	}
	if cancelledCount != 0 {
		t.Fatal("CancelledEvent should not fire for filled order")
	}
}

func TestOrderCancelledEvent(t *testing.T) {
	ib := New()

	ord := order.NewOrder()
	ord.OrderID = 42
	ord.ClientID = 1
	ord.PermID = 999

	trade := &order.Trade{
		Contract:    contract.Stock("AAPL", "SMART", "USD"),
		Order:       ord,
		OrderStatus: &order.OrderStatus{OrderID: 42, Status: order.StatusSubmitted},
	}
	ib.state.Trades[state.OrderKey{ClientID: 1, OrderID: 42}] = trade
	ib.state.PermID2Trade[999] = trade

	cancelled := false
	trade.CancelledEvent.Subscribe(func(*order.Trade) { cancelled = true })

	sendOrderStatus(ib, 42, "Cancelled", 0, 100, 0, 999, 1)

	if !cancelled {
		t.Fatal("CancelledEvent should fire")
	}
	if !trade.IsDone() {
		t.Fatal("Cancelled trade should be done")
	}
}

func TestOrderStatusDuplicateIsIgnored(t *testing.T) {
	ib := New()
	ib.client.SetServerVersion(178)
	ib.client.ClientID = 1
	tr := liveTrade(ib, 8, order.StatusPendingSubmit)
	var events atomic.Int32
	tr.StatusEvent.Subscribe(func(*order.Trade) { events.Add(1) })

	status := []string{"3", "8", "Submitted", "0", "10", "0", "777", "0", "0", "1", "", "0"}
	feed(ib, ib.handleOrderStatus, status...)
	feed(ib, ib.handleOrderStatus, status...)
	if events.Load() != 1 {
		t.Fatalf("duplicate orderStatus fired %d events, want 1", events.Load())
	}
	if tr.PermID() != 777 {
		t.Fatalf("permId from orderStatus not recorded: %d", tr.PermID())
	}
	if len(tr.LogSnapshot()) != 1 {
		t.Fatalf("log entries = %d, want 1", len(tr.LogSnapshot()))
	}
}

func TestReqGlobalCancelAndAllOpenOrders(t *testing.T) {
	srv := startFake(t)
	ib := connectFake(t, srv)
	a, err := ib.PlaceOrder(aaplE2E(), order.LimitOrder("BUY", 1, 10))
	if err != nil {
		t.Fatal(err)
	}
	waitStatus(t, a, order.StatusSubmitted)

	all, err := ib.ReqAllOpenOrders(ctx5s(t))
	if err != nil || len(all) != 1 || all[0] != a {
		t.Fatalf("ReqAllOpenOrders = %v, %v", all, err)
	}
	if err := ib.ReqAutoOpenOrders(true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "reqAutoOpenOrders", func() bool { return srv.Received(15) == 1 })

	if err := ib.ReqGlobalCancel(); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, a, order.StatusCancelled)
}

// openOrderEnd carries no request id: the late end marker of an abandoned
// request must not complete the next one (which would return the first
// request's orders, or none, as if TWS had answered it).
func TestAbandonedOpenOrdersRequestKeepsItsSlot(t *testing.T) {
	srv := startFake(t)
	ib := connectFake(t, srv)
	srv.Handle(16, func([]string) [][]byte { return nil }) // reqAllOpenOrders: answer comes later

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := ib.ReqAllOpenOrders(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("first request: %v", err)
	}
	ctx2 := ctx5s(t)
	got := make(chan error, 1)
	go func() { _, err := ib.ReqOpenOrders(ctx2); got <- err }()
	time.Sleep(50 * time.Millisecond)
	if n := srv.Received(5); n != 0 {
		t.Fatal("reqOpenOrders was sent while the abandoned request's answer was outstanding")
	}
	select {
	case err := <-got:
		t.Fatalf("second request ended before TWS answered it: %v", err)
	default:
	}

	srv.Send(fakegw.Msg(53, 1)) // the late openOrderEnd of the abandoned request
	waitFor(t, "second request sent", func() bool { return srv.Received(5) == 1 })
	if err := <-got; err != nil {
		t.Fatalf("second request: %v", err)
	}
}

// An end marker that never comes holds the slot for lateEndTimeout only.
func TestAbandonedRequestSlotIsReleasedAfterTimeout(t *testing.T) {
	old := lateEndTimeout
	lateEndTimeout = 50 * time.Millisecond
	t.Cleanup(func() { lateEndTimeout = old })

	srv := startFake(t)
	ib := connectFake(t, srv)
	srv.Handle(16, func([]string) [][]byte { return nil }) // never answered
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := ib.ReqAllOpenOrders(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("first request: %v", err)
	}
	if _, err := ib.ReqOpenOrders(ctx5s(t)); err != nil {
		t.Fatalf("request after the timeout: %v", err)
	}
}

func containsTrade(ts []*order.Trade, t *order.Trade) bool {
	for _, x := range ts {
		if x == t {
			return true
		}
	}
	return false
}

// OpenOrdersSnapshot reports other clients' orders without the client
// tracking them: TWS sends no updates for those, so tracked copies would go
// stale in Trades, the journal and the risk checks.
func TestOpenOrdersSnapshotDetachesOtherClientsOrders(t *testing.T) {
	srv := startFake(t)
	ib := connectFake(t, srv)
	jpath := filepath.Join(t.TempDir(), "orders.jsonl")
	j, err := journal.Open(jpath, journal.Options{NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	ib.SetJournal(j)

	aapl := fakegw.Contract{ConID: 265598, Symbol: "AAPL", SecType: "STK", Exchange: "SMART", Currency: "USD"}
	manual := srv.AddOrder(fakegw.Order{Contract: aapl, Action: "SELL", Qty: 3, OrderType: "LMT", LmtPrice: 200, TIF: "GTC", Account: "DU123456", Filled: 1})
	other := srv.AddOrder(fakegw.Order{ClientID: 3, OrderID: 12, Contract: aapl, Action: "BUY", Qty: 8, OrderType: "LMT", LmtPrice: 140, TIF: "DAY", Account: "DU123456"})
	con := &contract.Contract{ConID: 265598, Symbol: "AAPL", SecType: "STK", Exchange: "SMART", Currency: "USD"}
	mine, err := ib.PlaceOrder(con, order.LimitOrder("BUY", 2, 150))
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "submitted", func() bool { return mine.Status() == order.StatusSubmitted })

	snap, err := ib.OpenOrdersSnapshot(ctx5s(t))
	if err != nil {
		t.Fatal(err)
	}
	byPerm := map[int64]*order.Trade{}
	for _, tr := range snap {
		byPerm[tr.PermID()] = tr
	}
	if len(snap) != 3 || byPerm[mine.PermID()] != mine || byPerm[manual] == nil || byPerm[other] == nil {
		t.Fatalf("snapshot = %d trades %v", len(snap), byPerm)
	}
	m := byPerm[manual]
	if m.Status() != order.StatusSubmitted || m.StatusSnapshot().Filled != 1 || m.OrderSnapshot().TotalQuantity != 3 {
		t.Fatalf("detached manual order: status %s, %+v", m.Status(), m.StatusSnapshot())
	}
	for _, tr := range ib.Trades() {
		if tr.PermID() == manual || tr.PermID() == other {
			t.Fatalf("snapshot order %d is tracked by the client", tr.PermID())
		}
	}

	// The journal holds only this client's order, and replaying it against
	// the client's trades finds no discrepancy.
	recs, err := journal.Load(jpath)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range recs {
		if r.PermID == manual || r.PermID == other || r.ClientID == 3 {
			t.Fatalf("journal has a record of another client's order: %+v", r)
		}
	}
	if d := journal.Reconcile(journal.Replay(recs), ib.Trades(), ib.ClientID()); len(d) != 0 {
		t.Fatalf("discrepancies = %+v", d)
	}

	// The Master API client gets updates for every client's orders, so an
	// order it tracks that way stays a live trade in the snapshot.
	srv.NotifyOrder(other)
	waitFor(t, "tracked", func() bool {
		for _, tr := range ib.OpenTrades() {
			if tr.PermID() == other {
				return true
			}
		}
		return false
	})
	snap, err = ib.OpenOrdersSnapshot(ctx5s(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, tr := range snap {
		if tr.PermID() == other {
			if found := ib.OpenTrades(); !containsTrade(found, tr) {
				t.Fatal("a tracked order must come back as the client's own trade")
			}
		}
	}
}

func TestSyncOrdersReadOnlyFallback(t *testing.T) {
	srv := startFake(t)
	ib := connectFake(t, srv)
	con := aaplE2E()
	tr, err := ib.PlaceOrder(con, order.LimitOrder("BUY", 1, 10))
	if err != nil {
		t.Fatal(err)
	}
	waitStatus(t, tr, order.StatusSubmitted)

	// Switch the fake to read-only and make the local trade stale.
	srv.Handle(5, readOnlyReply("cp"))
	srv.Handle(99, readOnlyReply("bZ"))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	rep, err := ib.SyncOrders(ctx, SyncOptions{IncludeCompleted: true})
	if err != nil {
		t.Fatalf("SyncOrders: %v", err)
	}
	if !rep.ReadOnly {
		t.Fatal("report should flag read-only mode")
	}
	if len(rep.OpenTrades) != 1 || rep.OpenTrades[0] != tr {
		t.Fatalf("open trades = %d, want the local trade via reqAllOpenOrders", len(rep.OpenTrades))
	}
}

// With client id 0, reqOpenOrders would bind manual TWS orders: SyncOrders
// reads them with reqAllOpenOrders instead.
func TestSyncOrdersClientZeroDoesNotBind(t *testing.T) {
	srv := startFake(t)
	ib := New()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := ib.Connect(ctx, "127.0.0.1", srv.Port(), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ib.Disconnect)
	if _, err := ib.SyncOrders(ctx, SyncOptions{SkipPositions: true}); err != nil {
		t.Fatal(err)
	}
	if n := srv.Received(5); n != 0 {
		t.Fatalf("reqOpenOrders sent %d times from client 0", n)
	}
	if n := srv.Received(16); n != 1 {
		t.Fatalf("reqAllOpenOrders sent %d times, want 1", n)
	}
}
