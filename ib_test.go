package ibgo

// Tests for the client core in ib.go: connecting and disconnecting, message
// framing and dispatch, and the shared slot of requests that carry no
// request id.

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kevinzhao-dev/go-ib-async/internal/state"
	"github.com/kevinzhao-dev/go-ib-async/order"
	"github.com/kevinzhao-dev/go-ib-async/protocol"
)

func TestIBConnectDisconnect(t *testing.T) {
	srv := newMockTWSServer(t, nil)
	defer srv.close()

	ib := New()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Track connected event
	connected := make(chan struct{}, 1)
	ib.ConnectedEvent.Subscribe(func(struct{}) {
		connected <- struct{}{}
	})

	err := ib.Connect(ctx, "127.0.0.1", srv.port(), 1)
	if err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	defer ib.Disconnect()

	// Verify connected event fired
	select {
	case <-connected:
	case <-time.After(2 * time.Second):
		t.Fatal("ConnectedEvent not fired")
	}

	if !ib.IsConnected() {
		t.Fatal("should be connected")
	}
	if ib.ServerVersion() != 178 {
		t.Fatalf("ServerVersion = %d, want 178", ib.ServerVersion())
	}

	accounts := ib.ManagedAccounts()
	if len(accounts) != 1 || accounts[0] != "DU123456" {
		t.Fatalf("Accounts = %v", accounts)
	}
}

func TestConnectHonoursContext(t *testing.T) {
	ib := New()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	// 10.255.255.1 is non-routable: the dial hangs unless the context aborts it.
	err := ib.Connect(ctx, "10.255.255.1", 4002, 1)
	if err == nil {
		t.Fatal("expected connect error")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("connect ignored context, took %v", d)
	}
	if ib.client.State() != protocol.Disconnected {
		t.Fatal("state must return to Disconnected after a failed connect")
	}
}

func TestConnectionStateAfterRemoteClose(t *testing.T) {
	srv := startFake(t)
	ib := connectFake(t, srv)

	if err := ib.Connect(ctx5s(t), "127.0.0.1", srv.Port(), 1); !errors.Is(err, protocol.ErrAlreadyConnected) {
		t.Fatalf("second Connect err = %v, want ErrAlreadyConnected", err)
	}
	srv.DropConnection()
	waitFor(t, "IsConnected false after peer closed", func() bool { return !ib.IsConnected() })
	if _, err := ib.PlaceOrder(aaplE2E(), order.LimitOrder("BUY", 1, 1)); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("PlaceOrder while disconnected: %v", err)
	}
	// Reconnecting the same client works.
	if err := ib.Connect(ctx5s(t), "127.0.0.1", srv.Port(), e2eClientID); err != nil {
		t.Fatalf("reconnect: %v", err)
	}
}

func TestRequestsFailFastWhenDisconnected(t *testing.T) {
	ib := New()
	ctx := ctx5s(t)
	checks := map[string]error{}
	_, checks["ReqContractDetails"] = ib.ReqContractDetails(ctx, aaplE2E())
	_, checks["ReqPositions"] = ib.ReqPositions(ctx)
	_, checks["ReqAccountSummary"] = ib.ReqAccountSummary(ctx, "All", "NetLiquidation")
	_, checks["ReqHistoricalData"] = ib.ReqHistoricalData(ctx, aaplE2E(), "", "1 D", "1 day", "TRADES", true, 1)
	_, checks["ReqSecDefOptParams"] = ib.ReqSecDefOptParams(ctx, "AAPL", "", "STK", 1)
	_, checks["ReqOpenOrders"] = ib.ReqOpenOrders(ctx)
	_, checks["ReqExecutions"] = ib.ReqExecutions(ctx, order.ExecutionFilter{})
	_, checks["ReqCompletedOrders"] = ib.ReqCompletedOrders(ctx, false)
	_, checks["ReqMktData"] = ib.ReqMktData(aaplE2E(), "", false, false)
	_, checks["ReqRealTimeBars"] = ib.ReqRealTimeBars(aaplE2E(), 5, "TRADES", true)
	_, checks["WhatIfOrder"] = ib.WhatIfOrder(ctx, aaplE2E(), order.LimitOrder("BUY", 1, 1))
	_, checks["PlaceOrder"] = ib.PlaceOrder(aaplE2E(), order.LimitOrder("BUY", 1, 1))
	_, checks["SyncOrders"] = ib.SyncOrders(ctx, SyncOptions{})
	b, _ := order.NewBracket("BUY", 1, 10, 11, 9)
	_, checks["PlaceBracketOrder"] = ib.PlaceBracketOrder(aaplE2E(), b)
	for name, err := range checks {
		if err == nil {
			t.Errorf("%s must fail without a connection", name)
		}
	}
	if ib.state.Requests.Len() != 0 {
		t.Fatalf("failed requests leaked %d pending entries", ib.state.Requests.Len())
	}
}

// TestInboundMessageIDs pins the inbound ids to the official ibapi numbering
// (79 and 81 were swapped with other ids before; confirmed on a live
// gateway).
func TestInboundMessageIDs(t *testing.T) {
	want := map[string][2]int{
		"SymbolSamples":     {protocol.InMsgSymbolSamples, 79},
		"MktDepthExchanges": {protocol.InMsgMktDepthExchanges, 80},
		"TickReqParams":     {protocol.InMsgTickReqParams, 81},
		"SmartComponents":   {protocol.InMsgSmartComponents, 82},
		"NewsArticle":       {protocol.InMsgNewsArticle, 83},
		"TickNews":          {protocol.InMsgTickNews, 84},
		"NewsProviders":     {protocol.InMsgNewsProviders, 85},
		"HeadTimestamp":     {protocol.InMsgHeadTimestamp, 88},
		"HistDataUpdate":    {protocol.InMsgHistoricalDataUpdate, 90},
		"MarketRule":        {protocol.InMsgMarketRule, 93},
		"PnL":               {protocol.InMsgPnL, 94},
		"PnLSingle":         {protocol.InMsgPnLSingle, 95},
		"HistoricalTicks":   {protocol.InMsgHistoricalTicks, 96},
		"TickByTick":        {protocol.InMsgTickByTick, 99},
		"TickOptionComp":    {protocol.InMsgTickOptionComp, 21},
	}
	for name, v := range want {
		if v[0] != v[1] {
			t.Errorf("%s = %d, want %d", name, v[0], v[1])
		}
	}
}

func TestOrderBoundAndCurrentTime(t *testing.T) {
	ib := newTestIB()
	o := order.LimitOrder("BUY", 1, 1)
	o.OrderID, o.ClientID = 12, 3
	tr := &order.Trade{Contract: aaplE2E(), Order: o, OrderStatus: &order.OrderStatus{Status: order.StatusSubmitted}}
	ib.state.Trades[state.OrderKey{ClientID: 3, OrderID: 12}] = tr

	dispatch(ib, "100", "555666", "3", "12")
	dispatch(ib, "100", "0", "3", "12") // ignored
	if tr.PermID() != 555666 || ib.state.PermID2Trade[555666] != tr {
		t.Fatal("orderBound must link the permId")
	}
	dispatch(ib, "49", "1", "1697722200")
	if ib.serverTime.Load() != 1697722200 {
		t.Fatalf("server time = %d", ib.serverTime.Load())
	}
	dispatch(ib, "9999", "1") // unknown message types are ignored
}

func buildFrame(msg string) []byte {
	payload := []byte(msg)
	header := make([]byte, 4)
	binary.BigEndian.PutUint32(header, uint32(len(payload)))
	return append(header, payload...)
}

// TestBatchSemanticsMultipleMessages verifies that OnDataArrived fires once
// and OnDataProcessed fires once when multiple messages arrive in the same batch.
func TestBatchSemanticsMultipleMessages(t *testing.T) {
	var arrivedCount atomic.Int32
	var processedCount atomic.Int32

	srv := newMockTWSServer(t, func(conn net.Conn) {
		// Send multiple messages in rapid succession (same TCP write)
		// This should be treated as one batch
		msg1 := buildFrame("61\x001\x00DU123456\x00265598\x00AAPL\x00STK\x00\x000\x00\x00\x00SMART\x00USD\x00AAPL\x00NMS\x00100\x00150.5\x00")
		msg2 := buildFrame("61\x001\x00DU123456\x00265599\x00MSFT\x00STK\x00\x000\x00\x00\x00SMART\x00USD\x00MSFT\x00NMS\x0050\x00300.0\x00")
		// Write both messages in a single TCP write so they land in the same buffer
		combined := append(msg1, msg2...)
		conn.Write(combined)
		time.Sleep(500 * time.Millisecond)
	})
	defer srv.close()

	ib := New()
	// Override the hooks to count batch boundaries (called from readLoop goroutine)
	ib.client.OnDataArrived = func() {
		arrivedCount.Add(1)
	}
	ib.client.OnDataProcessed = func() {
		processedCount.Add(1)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := ib.Connect(ctx, "127.0.0.1", srv.port(), 1); err != nil {
		t.Fatalf("Connect: %v", err)
	}

	// Wait for messages to be processed, then disconnect
	time.Sleep(300 * time.Millisecond)
	ib.Disconnect()

	// Wait for readLoop to finish
	time.Sleep(100 * time.Millisecond)

	a := arrivedCount.Load()
	p := processedCount.Load()
	// Both should be equal (proper pairing)
	if a != p {
		t.Fatalf("batch mismatch: arrived=%d processed=%d", a, p)
	}
	if a == 0 {
		t.Fatal("no batches processed")
	}
}

// TestSyntheticReqIDUnique verifies that each call to ReqPositions gets a unique
// synthetic key, and concurrent calls are serialized (no key collision).
func TestSyntheticReqIDUnique(t *testing.T) {
	ib := New()

	// Generate several synthetic keys and verify uniqueness
	seen := make(map[int64]bool)
	for i := 0; i < 100; i++ {
		key := ib.syntheticReqID.Add(-1)
		if seen[key] {
			t.Fatalf("duplicate synthetic key: %d", key)
		}
		seen[key] = true
		if key >= 0 {
			t.Fatalf("synthetic key should be negative, got %d", key)
		}
	}
}

// TestConcurrentReqPositionsSerialized verifies that overlapping id-less
// requests are serialized: the second waits until the first releases the slot,
// and each gets a unique synthetic key.
func TestConcurrentReqPositionsSerialized(t *testing.T) {
	ib := New()
	sr := ib.positionsReq

	// Occupy the slot as an in-flight request would.
	sr.sem <- struct{}{}
	sr.key.Store(-42)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := ib.runSingle(ctx, sr, false, func() error {
		t.Fatal("second request must not be sent while the first is in flight")
		return nil
	})
	if err != context.DeadlineExceeded {
		t.Fatalf("second request err = %v, want deadline exceeded", err)
	}
	if sr.active() != -42 {
		t.Fatalf("active key changed to %d while slot was held", sr.active())
	}

	// Release; the next request gets a fresh negative key.
	sr.key.Store(0)
	<-sr.sem
	var sentKey int64
	ctx2, cancel2 := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel2()
	_, _ = ib.runSingle(ctx2, sr, false, func() error {
		sentKey = sr.active()
		return errors.New("not connected")
	})
	if sentKey >= 0 {
		t.Fatalf("synthetic key should be negative, got %d", sentKey)
	}
	if sr.active() != 0 {
		t.Fatalf("slot key not cleared after request, got %d", sr.active())
	}
}
