package ibgo

// Tests for executions and fills: linking fills to trades, partial fills,
// duplicate executions, commission reports, and fills around cancels and
// SyncOrders.

import (
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/kevinzhao-dev/go-ib-async/contract"
	"github.com/kevinzhao-dev/go-ib-async/internal/fakegw"
	"github.com/kevinzhao-dev/go-ib-async/internal/state"
	"github.com/kevinzhao-dev/go-ib-async/journal"
	"github.com/kevinzhao-dev/go-ib-async/order"
	"github.com/kevinzhao-dev/go-ib-async/protocol"
)

func TestExecDetailsFillLinkedToTrade(t *testing.T) {
	ib := New()
	ib.client.SetServerVersion(178)

	// Create a trade
	con := contract.Stock("AAPL", "SMART", "USD")
	con.ConID = 265598
	ord := order.NewOrder()
	ord.OrderID = 42
	ord.ClientID = 1
	ord.PermID = 999

	trade := &order.Trade{
		Contract:    con,
		Order:       ord,
		OrderStatus: &order.OrderStatus{OrderID: 42, Status: order.StatusSubmitted},
	}

	key := state.OrderKey{ClientID: 1, OrderID: 42}
	ib.state.Trades[key] = trade
	ib.state.PermID2Trade[999] = trade

	// Track FillEvent emission
	fillReceived := false
	trade.FillEvent.Subscribe(func(f *order.Fill) {
		fillReceived = true
	})

	// Simulate execDetails message (msgId=11)
	// Format: msgId, version, reqId, orderId, conId, symbol, secType, lastTradeDate,
	//         strike, right, multiplier, exchange, currency, localSymbol, tradingClass,
	//         execId, time, acctNumber, exchange, side, shares, price, permId, clientId,
	//         liquidation, cumQty, avgPrice, orderRef, evRule, evMultiplier, modelCode, lastLiquidity
	fields := []string{
		"11", "-1",
		"42",
		"265598", "AAPL", "STK", "", "0", "", "", "SMART", "USD", "", "",
		"exec001", "20260409 10:00:00", "DU123", "SMART", "BOT",
		"50", "150.50", "999", "1", "0", "50", "150.50",
		"", "", "0", "", "1",
		"0", // pendingPriceRevision (serverVersion >= 178)
	}
	reader := protocol.NewFieldReader(fields)
	reader.Skip(1) // skip msgId
	ib.handleExecDetails(reader)

	// Verify fill is linked to trade
	if len(trade.Fills) != 1 {
		t.Fatalf("trade should have 1 fill, got %d", len(trade.Fills))
	}
	if trade.Fills[0].Execution.Shares != 50 {
		t.Fatalf("fill shares = %g, want 50", trade.Fills[0].Execution.Shares)
	}
	if trade.Fills[0].Execution.Price != 150.50 {
		t.Fatalf("fill price = %g, want 150.50", trade.Fills[0].Execution.Price)
	}
	if trade.Fills[0].Contract.Symbol != "AAPL" {
		t.Fatalf("fill contract symbol = %q, want AAPL", trade.Fills[0].Contract.Symbol)
	}

	// Verify log entry
	found := false
	for _, entry := range trade.Log {
		if entry.Message == "Fill 50@150.5" {
			found = true
		}
	}
	if !found {
		t.Fatal("trade log should have fill entry")
	}

	// FillEvent is only emitted for live fills (reqId not in pending requests)
	// Since reqId=-1 is not pending, this should be treated as live
	if !fillReceived {
		t.Fatal("FillEvent should have been emitted for live fill")
	}
}

func TestExecDetailsDuplicateFillIgnored(t *testing.T) {
	ib := New()
	ib.client.SetServerVersion(178)

	con := contract.Stock("AAPL", "SMART", "USD")
	ord := order.NewOrder()
	ord.OrderID = 42
	ord.ClientID = 1
	ord.PermID = 999
	trade := &order.Trade{
		Contract:    con,
		Order:       ord,
		OrderStatus: &order.OrderStatus{Status: order.StatusSubmitted},
	}
	ib.state.Trades[state.OrderKey{ClientID: 1, OrderID: 42}] = trade
	ib.state.PermID2Trade[999] = trade

	fields := []string{
		"11", "-1", "42",
		"265598", "AAPL", "STK", "", "0", "", "", "SMART", "USD", "", "",
		"exec001", "20260409 10:00:00", "DU123", "SMART", "BOT",
		"50", "150.50", "999", "1", "0", "50", "150.50",
		"", "", "0", "", "1", "0",
	}

	// Process same exec twice
	r1 := protocol.NewFieldReader(fields)
	r1.Skip(1)
	ib.handleExecDetails(r1)

	r2 := protocol.NewFieldReader(fields)
	r2.Skip(1)
	ib.handleExecDetails(r2)

	// Should still have only 1 fill (duplicate ignored)
	if len(trade.Fills) != 1 {
		t.Fatalf("duplicate fill should be ignored, got %d fills", len(trade.Fills))
	}
}

func TestOrderKeyForExec_APIOrder(t *testing.T) {
	exec := &order.Execution{ClientID: 1, OrderID: 42, PermID: 999}
	key := orderKeyForExec(exec)
	if key.ClientID != 1 || key.OrderID != 42 {
		t.Fatalf("API exec key = %+v, want {1, 42}", key)
	}
}

func TestOrderKeyForExec_ManualOrder(t *testing.T) {
	exec := &order.Execution{ClientID: 0, OrderID: 0, PermID: 12345}
	key := orderKeyForExec(exec)
	if key.ClientID != 0 || key.OrderID != 12345 {
		t.Fatalf("manual exec key = %+v, want {0, 12345}", key)
	}
}

func sendExecDetails(t *testing.T, ib *IB, execID string, shares, price float64, permID, clientID, orderID int64) {
	t.Helper()
	fields := []string{
		"11", "-1",
		itoa(orderID),
		"265598", "AAPL", "STK", "", "0", "", "", "SMART", "USD", "", "",
		execID, "20260409 10:00:00", "DU123", "SMART", "BOT",
		ftoa(shares), ftoa(price), itoa(permID), itoa(clientID), "0",
		ftoa(shares), ftoa(price),
		"", "", "0", "", "1", "0",
	}
	r := protocol.NewFieldReader(fields)
	r.Skip(1)
	ib.handleExecDetails(r)
}

func TestPartialFillAccumulation(t *testing.T) {
	ib := New()
	ib.client.SetServerVersion(178)

	con := contract.Stock("AAPL", "SMART", "USD")
	con.ConID = 265598
	ord := order.NewOrder()
	ord.OrderID = 42
	ord.ClientID = 1
	ord.PermID = 999
	ord.TotalQuantity = 100

	trade := &order.Trade{
		Contract:    con,
		Order:       ord,
		OrderStatus: &order.OrderStatus{OrderID: 42, Status: order.StatusSubmitted},
	}
	ib.state.Trades[state.OrderKey{ClientID: 1, OrderID: 42}] = trade
	ib.state.PermID2Trade[999] = trade

	// First partial fill: 30 shares
	sendExecDetails(t, ib, "exec001", 30, 150.00, 999, 1, 42)

	if trade.FilledQty() != 30 {
		t.Fatalf("after first fill: FilledQty=%g, want 30", trade.FilledQty())
	}
	if trade.RemainingQty() != 70 {
		t.Fatalf("after first fill: RemainingQty=%g, want 70", trade.RemainingQty())
	}

	// Second partial fill: 50 shares
	sendExecDetails(t, ib, "exec002", 50, 150.25, 999, 1, 42)

	if trade.FilledQty() != 80 {
		t.Fatalf("after second fill: FilledQty=%g, want 80", trade.FilledQty())
	}
	if trade.RemainingQty() != 20 {
		t.Fatalf("after second fill: RemainingQty=%g, want 20", trade.RemainingQty())
	}

	// Final fill: 20 shares
	sendExecDetails(t, ib, "exec003", 20, 150.50, 999, 1, 42)

	if trade.FilledQty() != 100 {
		t.Fatalf("after final fill: FilledQty=%g, want 100", trade.FilledQty())
	}
	if trade.RemainingQty() != 0 {
		t.Fatalf("after final fill: RemainingQty=%g, want 0", trade.RemainingQty())
	}
	if len(trade.Fills) != 3 {
		t.Fatalf("expected 3 fills, got %d", len(trade.Fills))
	}
}

func TestExecDetailsDuplicateFiresOneEvent(t *testing.T) {
	ib := New()
	ib.client.SetServerVersion(178)
	tr := liveTrade(ib, 42, order.StatusSubmitted)
	tr.Order.ClientID = 1
	ib.state.Trades[state.OrderKey{ClientID: 1, OrderID: 42}] = tr
	var fills atomic.Int32
	tr.FillEvent.Subscribe(func(*order.Fill) { fills.Add(1) })

	sendExecDetails(t, ib, "dup1", 5, 100, 999, 1, 42)
	sendExecDetails(t, ib, "dup1", 5, 100, 999, 1, 42)
	if fills.Load() != 1 || tr.FilledQty() != 5 {
		t.Fatalf("fill events = %d, filled = %g", fills.Load(), tr.FilledQty())
	}
}

func TestStateAccessorsAndFills(t *testing.T) {
	srv := startFake(t)
	ib := connectFake(t, srv)
	tr, err := ib.PlaceOrder(aaplE2E(), order.LimitOrder("BUY", 3, 10))
	if err != nil {
		t.Fatal(err)
	}
	waitStatus(t, tr, order.StatusSubmitted)
	if err := srv.Fill(e2eClientID, tr.Order.OrderID, 3, 10); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, tr, order.StatusFilled)
	waitFor(t, "fills", func() bool { return len(ib.Fills()) == 1 })
	if f := ib.Fills()[0]; f.Execution.Shares != 3 || f.Contract.Symbol != "AAPL" {
		t.Fatalf("fill = %+v", f)
	}
	if len(ib.Trades()) != 1 || len(ib.OpenTrades()) != 0 {
		t.Fatal("trade bookkeeping")
	}
}

func TestTradeFillsCarryCommission(t *testing.T) {
	srv := startFake(t)
	ib := connectFake(t, srv)
	if ib.TradeFills(nil) != nil {
		t.Fatal("nil trade")
	}
	tr, err := ib.PlaceOrder(aaplE2E(), order.MarketOrder("BUY", 2))
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "commission", func() bool {
		f := ib.TradeFills(tr)
		return len(f) == 1 && f[0].CommissionReport != nil && f[0].CommissionReport.Commission == 1
	})
	f := ib.TradeFills(tr)
	f[0].Time = f[0].Time.AddDate(1, 0, 0)
	if tr.FillsSnapshot()[0].Time.Equal(f[0].Time) {
		t.Fatal("TradeFills must return copies")
	}
}

func TestFillSnapshotBeforeCommission(t *testing.T) {
	srv := startFake(t)
	ib := connectFake(t, srv)
	tr, err := ib.PlaceOrder(aaplE2E(), order.LimitOrder("BUY", 1, 100))
	if err != nil {
		t.Fatal(err)
	}
	roundTrip(t, ib)
	snapshots := make(chan []*order.Fill, 1)
	tr.FillEvent.Subscribe(func(*order.Fill) { snapshots <- tr.FillsSnapshot() })
	if err := srv.Fill(e2eClientID, tr.Order.OrderID, 1, 100); err != nil {
		t.Fatal(err)
	}
	roundTrip(t, ib) // both the execution and its later commission were processed
	var before []*order.Fill
	select {
	case before = <-snapshots:
	default:
		t.Fatal("no fill event")
	}
	after := tr.FillsSnapshot()
	if len(before) != 1 || len(after) != 1 {
		t.Fatalf("fill counts before and after commission: %d, %d", len(before), len(after))
	}
	if before[0].CommissionReport.ExecID != "" || after[0].CommissionReport.Commission != 1 ||
		after[0].CommissionReport.ExecID != before[0].Execution.ExecID {
		t.Fatalf("commission changed a published snapshot: before %+v, after %+v", before[0].CommissionReport, after[0].CommissionReport)
	}
}

func TestFillWhileCancelIsPending(t *testing.T) {
	srv := startFake(t)
	ib := connectFake(t, srv)
	tr, err := ib.PlaceOrder(aaplE2E(), order.LimitOrder("BUY", 2, 100))
	if err != nil {
		t.Fatal(err)
	}
	roundTrip(t, ib)
	cancelled := tr.CancelledEvent.Once()
	srv.Handle(protocol.MsgCancelOrder, func([]string) [][]byte { return nil })
	if _, err := ib.CancelOrder(tr.Order); err != nil {
		t.Fatal(err)
	}
	roundTrip(t, ib)
	if tr.Status() != order.StatusPendingCancel || len(ib.OpenTrades()) != 1 {
		t.Fatalf("before broker confirmation: status %s, open trades %d", tr.Status(), len(ib.OpenTrades()))
	}
	if err := srv.Fill(e2eClientID, tr.Order.OrderID, 2, 100); err != nil {
		t.Fatal(err)
	}
	srv.Handle(protocol.MsgReqCurrentTime, func([]string) [][]byte {
		return [][]byte{
			fakegw.Msg(protocol.InMsgErrMsg, 2, tr.Order.OrderID, 10148, "Order cannot be cancelled, state: Filled.", ""),
			fakegw.Msg(protocol.InMsgCurrentTime, 1, 1795753114),
		}
	})
	roundTrip(t, ib)
	if tr.Status() != order.StatusFilled || tr.FilledQty() != 2 || len(ib.OpenTrades()) != 0 {
		t.Errorf("after fill: status %s, filled %g, open trades %d", tr.Status(), tr.FilledQty(), len(ib.OpenTrades()))
	}
	select {
	case <-cancelled:
		t.Error("cancelled event for an order that filled")
	default:
	}
}

func TestPartialFillCancelAndRepeatedSync(t *testing.T) {
	srv := startFake(t)
	con := aaplE2E()
	srv.SetPosition(fakegw.Contract{ConID: con.ConID, Symbol: con.Symbol, SecType: con.SecType}, 2, 90)
	ib := connectFake(t, srv)
	path := filepath.Join(t.TempDir(), "orders.jsonl")
	j, err := journal.Open(path, journal.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ib.SetJournal(nil)
		if err := j.Close(); err != nil {
			t.Error(err)
		}
	})
	ib.SetJournal(j)
	tr, err := ib.PlaceOrder(con, order.LimitOrder("SELL", 2.5, 100))
	if err != nil {
		t.Fatal(err)
	}
	roundTrip(t, ib)
	id := tr.Order.OrderID
	if err := srv.Fill(e2eClientID, id, 0.25, 100); err != nil {
		t.Fatal(err)
	}
	if err := srv.Fill(e2eClientID, id, 0.75, 102); err != nil {
		t.Fatal(err)
	}
	roundTrip(t, ib)
	if _, err := ib.CancelOrder(tr.Order); err != nil {
		t.Fatal(err)
	}
	roundTrip(t, ib)
	for range 2 {
		report, err := ib.SyncOrders(ctx5s(t), SyncOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if report.NewFills != 0 || len(report.Positions) != 1 || report.Positions[0].Position != 1 {
			t.Fatalf("unexpected sync report: %+v", report)
		}
	}
	if st := tr.StatusSnapshot(); st.Status != order.StatusCancelled || st.Filled != 1 || st.Remaining != 1.5 || st.AvgFillPrice != 101.5 {
		t.Errorf("order status after cancel and sync: %+v", st)
	}
	if len(ib.Fills()) != 2 || tr.FilledQty() != 1 || len(ib.OpenTrades()) != 0 {
		t.Errorf("fills %d, filled %g, open trades %d", len(ib.Fills()), tr.FilledQty(), len(ib.OpenTrades()))
	}
	records, err := journal.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	e := journal.Replay(records)[journal.Key{ClientID: e2eClientID, OrderID: id}]
	if e == nil || e.Filled != 1 || e.AvgFillPrice != 101.5 || len(e.Fills) != 2 || !e.CancelRequested || e.Status != order.StatusCancelled {
		t.Fatalf("replayed order after partial fills and cancel: %+v", e)
	}
	// Gross P&L is 11.5. The gateway reports it net of the two $1 commissions.
	if e.Commission != 2 || e.RealizedPNL != 9.5 {
		t.Errorf("after repeated sync: commission %g, realized P&L %g; want 2 and 9.5", e.Commission, e.RealizedPNL)
	}
}
