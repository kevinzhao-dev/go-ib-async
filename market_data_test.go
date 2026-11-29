package ibgo

// Tests for the market data requests in api_market.go: ReqMktData,
// ReqTickers, ReqMarketDataType, tick-by-tick, depth and real-time bars.

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/kevinzhao-dev/go-ib-async/contract"
	"github.com/kevinzhao-dev/go-ib-async/internal/fakegw"
	"github.com/kevinzhao-dev/go-ib-async/market"
)

func TestReqMktDataSnapshot(t *testing.T) {
	srv := startFake(t)
	srv.Handle(1, func(req []string) [][]byte {
		id := req[2]
		if req[17] != "1" { // streaming request: no snapshot end
			return nil
		}
		return [][]byte{
			fakegw.Msg(1, 6, id, 1, 150.0, 100.0, 0),
			fakegw.Msg(1, 6, id, 2, 150.1, 200.0, 0),
			fakegw.Msg(57, 1, id),
		}
	})
	ib := connectFake(t, srv)
	tk, err := ib.ReqMktData(aaplE2E(), "", true, false)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "snapshot end", func() bool { return ib.state.Requests.Len() == 0 })
	if tk.Bid != 150 || tk.Ask != 150.1 || tk.BidSize != 100 || tk.AskSize != 200 {
		t.Fatalf("ticker bid %g/%g ask %g/%g", tk.Bid, tk.BidSize, tk.Ask, tk.AskSize)
	}
	// TWS ends snapshot subscriptions itself: the request id is released.
	ib.state.Mu.RLock()
	left := len(ib.state.ReqID2Ticker)
	ib.state.Mu.RUnlock()
	if left != 0 {
		t.Fatalf("%d tickers still registered after snapshot end", left)
	}

	// Streaming subscriptions are cancelled by contract key (conId).
	if _, err := ib.ReqMktData(aaplE2E(), "", false, false); err != nil {
		t.Fatal(err)
	}
	ib.CancelMktData(aaplE2E())
	waitFor(t, "cancelMktData", func() bool { return srv.Received(2) == 1 })
}

func TestReqTickersWaitsForAllSnapshots(t *testing.T) {
	srv := startFake(t)
	srv.Handle(1, func(req []string) [][]byte {
		id := req[2]
		if req[4] == "NOPE" {
			return [][]byte{fakegw.Msg(4, 2, id, 354, "Requested market data is not subscribed.", "")}
		}
		return [][]byte{
			fakegw.Msg(58, 1, id, 3),
			fakegw.Msg(4, 2, id, 10091, "Part of requested market data requires additional subscription for API.", ""),
			fakegw.Msg(1, 6, id, 75, 355.58, 0, 0),
			fakegw.Msg(57, 1, id),
		}
	})
	ib := connectFake(t, srv)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	a := aaplE2E()
	n := &contract.Contract{ConID: 9, Symbol: "NOPE", SecType: "STK", Exchange: "SMART", Currency: "USD"}
	tickers, err := ib.ReqTickers(ctx, a, n)
	if len(tickers) != 2 || tickers[0].Snapshot().Close != 355.58 || tickers[0].Snapshot().MarketDataType != 3 {
		t.Fatalf("tickers = %+v", tickers)
	}
	var ibe *IBError
	if !errors.As(err, &ibe) || ibe.Code != 354 {
		t.Fatalf("err = %v, want joined 354", err)
	}
	ib.state.Mu.RLock()
	left := len(ib.state.ReqID2Ticker)
	ib.state.Mu.RUnlock()
	if left != 0 {
		t.Fatalf("%d snapshot requests not released", left)
	}
}

func TestUnqualifiedTickersDoNotCollide(t *testing.T) {
	srv := startFake(t)
	ib := connectFake(t, srv)
	c1 := contract.Stock("AAPL", "SMART", "USD") // conId 0
	c2 := contract.Stock("MSFT", "SMART", "USD") // conId 0
	t1, err := ib.ReqMktData(c1, "", false, false)
	if err != nil {
		t.Fatal(err)
	}
	t2, err := ib.ReqMktData(c2, "", false, false)
	if err != nil {
		t.Fatal(err)
	}
	ib.CancelMktData(c1)

	ib.state.Mu.RLock()
	defer ib.state.Mu.RUnlock()
	if len(ib.state.ReqID2Ticker) != 1 {
		t.Fatalf("subscriptions left = %d, want 1", len(ib.state.ReqID2Ticker))
	}
	for _, tk := range ib.state.ReqID2Ticker {
		if tk != t2 || tk == t1 {
			t.Fatal("CancelMktData cancelled the wrong subscription")
		}
	}
}

func TestReqMarketDataType(t *testing.T) {
	srv := startFake(t)
	ib := connectFake(t, srv)
	for _, bad := range []int{0, 5} {
		if err := ib.ReqMarketDataType(bad); err == nil {
			t.Fatalf("type %d must be rejected", bad)
		}
	}
	if err := ib.ReqMarketDataType(3); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "reqMarketDataType", func() bool { return srv.Received(59) == 1 })
	if req := srv.LastRequest(59); len(req) != 3 || req[2] != "3" {
		t.Fatalf("reqMarketDataType = %q", req)
	}
}

func TestReqMarketDataTypeValidation(t *testing.T) {
	ib := newTestIB()
	if err := ib.ReqMarketDataType(7); err == nil {
		t.Fatal("invalid type accepted")
	}
	if err := ib.ReqMarketDataType(3); err == nil {
		t.Fatal("not connected: expected send error")
	}
	if ib.mdType.Load() != 0 {
		t.Fatal("failed request must not be remembered")
	}
}

func TestTickByTickAndDepthSubscriptions(t *testing.T) {
	srv := startFake(t)
	ib := connectFake(t, srv)
	fx := &contract.Contract{ConID: 12087792, Symbol: "EUR", SecType: "CASH", Exchange: "IDEALPRO", Currency: "USD"}
	if _, err := ib.ReqTickByTickData(fx, "Bogus", 0, false); err == nil {
		t.Fatal("invalid tick type accepted")
	}
	t1, err := ib.ReqTickByTickData(fx, TickByTickBidAsk, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	t2, err := ib.ReqMktDepth(fx, 5, false)
	if err != nil {
		t.Fatal(err)
	}
	t3, err := ib.ReqMktData(fx, "", false, false)
	if err != nil {
		t.Fatal(err)
	}
	if t1 != t2 || t2 != t3 {
		t.Fatal("subscriptions of one contract must share the ticker")
	}
	waitFor(t, "requests", func() bool { return srv.Received(97) == 1 && srv.Received(10) == 1 && srv.Received(1) == 1 })
	ib.CancelTickByTickData(fx, TickByTickMidPoint) // not subscribed: no-op
	ib.CancelTickByTickData(fx, TickByTickBidAsk)
	ib.CancelMktDepth(fx, true) // smart depth not subscribed: no-op
	ib.CancelMktDepth(fx, false)
	waitFor(t, "cancels", func() bool { return srv.Received(98) == 1 && srv.Received(11) == 1 })
	ib.state.Mu.RLock()
	_, stillThere := ib.state.Tickers[fx.Key()]
	ib.state.Mu.RUnlock()
	if !stillThere {
		t.Fatal("ticker dropped while ReqMktData still uses it")
	}
	ib.CancelMktData(fx)
	ib.state.Mu.RLock()
	_, stillThere = ib.state.Tickers[fx.Key()]
	ib.state.Mu.RUnlock()
	if stillThere {
		t.Fatal("ticker kept after the last subscription")
	}
}

// One ticker holds one book: a second depth stream for the contract, SMART
// or not, is refused until the first is cancelled.
func TestOneDepthSubscriptionPerContract(t *testing.T) {
	srv := startFake(t)
	ib := connectFake(t, srv)
	if _, err := ib.ReqMktDepth(aaplE2E(), 5, false); err != nil {
		t.Fatal(err)
	}
	if _, err := ib.ReqMktDepth(aaplE2E(), 5, true); !errors.Is(err, ErrDepthSubscribed) {
		t.Fatalf("second depth request: err = %v, want ErrDepthSubscribed", err)
	}
	ib.CancelMktDepth(aaplE2E(), false)
	if _, err := ib.ReqMktDepth(aaplE2E(), 5, true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "depth requests", func() bool { return srv.Received(10) == 2 && srv.Received(11) == 1 })
}

// Ticks requested with numberOfTicks > 0 arrive as historicalTicks*
// messages with the tick-by-tick request id, before the live ticks.
func TestTickByTickBackfill(t *testing.T) {
	srv := startFake(t)
	ib := connectFake(t, srv)
	tk, err := ib.ReqTickByTickData(aaplE2E(), TickByTickBidAsk, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var bids []float64
	tk.UpdateEvent.Subscribe(func(t *market.Ticker) {
		mu.Lock()
		defer mu.Unlock()
		for _, x := range t.TickByTicks {
			bids = append(bids, x.(market.TickByTickBidAsk).BidPrice)
		}
	})
	waitFor(t, "tick-by-tick request", func() bool { return srv.Received(97) == 1 })
	id := srv.LastRequest(97)[1]
	srv.Handle(49, func([]string) [][]byte {
		return [][]byte{
			fakegw.Msg(97, id, 1, 1795753100, 0, 100.25, 100.5, 3, 4, 1), // backfill
			fakegw.Msg(99, id, 3, 1795753110, 100.3, 100.55, 5, 6, 0),    // live
			fakegw.Msg(49, 1, 1795753114),
		}
	})
	roundTrip(t, ib)
	waitFor(t, "ticks", func() bool { mu.Lock(); defer mu.Unlock(); return len(bids) == 2 })
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(bids, []float64{100.25, 100.3}) {
		t.Fatalf("bids = %v, want the backfill then the live tick", bids)
	}
	if d := tk.Snapshot(); d.Bid != 100.3 || d.Ask != 100.55 {
		t.Fatalf("bid/ask = %v/%v", d.Bid, d.Ask)
	}
}

func TestReqRealTimeBarsAndCancel(t *testing.T) {
	srv := startFake(t)
	srv.Handle(50, func(req []string) [][]byte {
		return [][]byte{fakegw.Msg(50, 3, req[2], 1697722200, 174.0, 175.0, 173.5, 174.5, 1000.0, 174.2, 12)}
	})
	ib := connectFake(t, srv)
	rtbl, err := ib.ReqRealTimeBars(aaplE2E(), 5, "TRADES", true)
	if err != nil {
		t.Fatal(err)
	}
	// The reader appends under the list's own lock: read through Snapshot.
	waitFor(t, "real-time bar", func() bool { return len(rtbl.Snapshot()) == 1 })
	b := rtbl.Snapshot()[0]
	if !b.Time.Equal(time.Unix(1697722200, 0)) || b.Open != 174 || b.High != 175 || b.Low != 173.5 || b.Close != 174.5 || b.WAP != 174.2 || b.Count != 12 {
		t.Fatalf("bar = %+v", b)
	}
	ib.CancelRealTimeBars(rtbl)
	waitFor(t, "cancelRealTimeBars", func() bool { return srv.Received(51) == 1 })
	ib.state.Mu.RLock()
	_, still := ib.state.ReqID2Subscriber[rtbl.ReqID]
	ib.state.Mu.RUnlock()
	if still {
		t.Fatal("subscription must be removed")
	}
}
