package ibgo

// Tests for subscriptions.go: streaming subscriptions are restored after a
// reconnect, a cancel goes out after the initial send and is not undone by a
// restore, and Disconnect forgets the session's subscriptions.

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kevinzhao-dev/go-ib-async/contract"
	"github.com/kevinzhao-dev/go-ib-async/internal/fakegw"
	"github.com/kevinzhao-dev/go-ib-async/market"
)

// fakeSub is a market data subscription whose sends and cancels are
// recorded instead of going to the network.
type fakeSub struct {
	mu      sync.Mutex
	sends   []int64
	cancels []int64
	fail    atomic.Bool
	// block, when set, is called by every send after the first one.
	block func()
}

func (f *fakeSub) sub(con *contract.Contract) *subscription {
	return &subscription{
		kind: subMktData, con: con, ticker: market.NewTicker(con),
		send: func(reqID int64) error {
			f.mu.Lock()
			n := len(f.sends)
			f.mu.Unlock()
			if n > 0 && f.block != nil {
				f.block()
			}
			if f.fail.Load() {
				return errors.New("not connected")
			}
			f.mu.Lock()
			f.sends = append(f.sends, reqID)
			f.mu.Unlock()
			return nil
		},
		cancel: func(reqID int64) error {
			f.mu.Lock()
			f.cancels = append(f.cancels, reqID)
			f.mu.Unlock()
			return nil
		},
	}
}

func (f *fakeSub) counts() (sends, cancels []int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int64(nil), f.sends...), append([]int64(nil), f.cancels...)
}

func numSubs(ib *IB) int {
	ib.subsMu.Lock()
	defer ib.subsMu.Unlock()
	return len(ib.subs)
}

// A re-send that fails (the connection dropped again during the restore)
// keeps the subscription for the next reconnect.
func TestRestoreKeepsFailedSubscriptions(t *testing.T) {
	ib := newTestIB()
	ib.connEpoch.Store(1)
	f := &fakeSub{}
	if _, err := ib.startSub(f.sub(aaplE2E())); err != nil {
		t.Fatal(err)
	}

	ib.connEpoch.Add(1)
	f.fail.Store(true)
	ib.restoreSubscriptions()
	if n := numSubs(ib); n != 1 {
		t.Fatalf("%d subscriptions after a failed restore, want 1", n)
	}

	ib.connEpoch.Add(1)
	f.fail.Store(false)
	ib.restoreSubscriptions()
	sends, _ := f.counts()
	if len(sends) != 2 {
		t.Fatalf("sends = %v, want the initial send and one restore", sends)
	}

	ib.CancelMktData(aaplE2E())
	if _, cancels := f.counts(); len(cancels) != 1 || cancels[0] != sends[1] {
		t.Fatalf("cancels = %v, want the restored request id %d", cancels, sends[1])
	}
	if n := numSubs(ib); n != 0 {
		t.Fatalf("%d subscriptions left", n)
	}
}

// A subscription that was never re-sent on the current connection is
// unknown to TWS: cancelling it sends nothing.
func TestCancelStaleSubscriptionSendsNothing(t *testing.T) {
	ib := newTestIB()
	ib.connEpoch.Store(1)
	f := &fakeSub{}
	if _, err := ib.startSub(f.sub(aaplE2E())); err != nil {
		t.Fatal(err)
	}
	ib.connEpoch.Add(1) // reconnected, not restored yet
	ib.CancelMktData(aaplE2E())
	if _, cancels := f.counts(); len(cancels) != 0 {
		t.Fatalf("cancel sent for a request id of an old connection: %v", cancels)
	}
	if n := numSubs(ib); n != 0 {
		t.Fatalf("%d subscriptions left", n)
	}
}

// A cancel that arrives while the restore is running is not undone by it.
func TestCancelDuringRestoreSticks(t *testing.T) {
	ib := newTestIB()
	ib.connEpoch.Store(1)
	entered := make(chan struct{})
	release := make(chan struct{})
	a := &fakeSub{block: func() { close(entered); <-release }}
	b := &fakeSub{}
	if _, err := ib.startSub(a.sub(aaplE2E())); err != nil { // lower id: restored first
		t.Fatal(err)
	}
	if _, err := ib.startSub(b.sub(msftE2E())); err != nil {
		t.Fatal(err)
	}

	ib.connEpoch.Add(1)
	restored := make(chan struct{})
	go func() { ib.restoreSubscriptions(); close(restored) }()
	<-entered // the restore is re-sending a

	cancelled := make(chan bool, 1)
	go func() { cancelled <- ib.endSubByContract(subMktData, "", msftE2E()) }()
	time.Sleep(20 * time.Millisecond) // the cancel is now waiting for the restore
	close(release)
	<-restored
	if !<-cancelled {
		t.Fatal("cancel during the restore found no subscription")
	}

	// b is either never re-sent, or re-sent and then cancelled.
	sends, cancels := b.counts()
	if len(sends)-1 != len(cancels) {
		t.Fatalf("b still active at TWS: sends %v, cancels %v", sends, cancels)
	}
	if n := numSubs(ib); n != 1 {
		t.Fatalf("%d subscriptions left, want only a", n)
	}
}

// Subscriptions made on the current connection (here from a ConnectedEvent
// handler) are not re-sent by the restore; they are after a reconnect.
func TestRestoreSkipsSubscriptionsOfCurrentConnection(t *testing.T) {
	srv := startFake(t)
	srv.Handle(49, func([]string) [][]byte { return [][]byte{fakegw.Msg(49, 1, 1795753114)} })
	ib := New()
	var once sync.Once
	subErr := make(chan error, 1)
	ib.ConnectedEvent.Subscribe(func(struct{}) {
		once.Do(func() {
			_, err := ib.ReqMktData(aaplE2E(), "", false, false)
			subErr <- err
		})
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := DefaultReconnectConfig()
	cfg.RetryDelay = 20 * time.Millisecond
	cfg.ProbeInterval = 0
	cfg.SyncOrders = false
	connected := make(chan struct{}, 4)
	go ib.ConnectWithReconnect(ctx, "127.0.0.1", srv.Port(), e2eClientID, cfg, func() { connected <- struct{}{} })
	<-connected
	if err := <-subErr; err != nil {
		t.Fatal(err)
	}

	// A round trip after the restore: a duplicate reqMktData would arrive
	// before the reqCurrentTime.
	roundTrip := func() {
		t.Helper()
		ctx2, cancel2 := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel2()
		if _, err := ib.ReqCurrentTime(ctx2); err != nil {
			t.Fatal(err)
		}
	}
	roundTrip()
	if n := srv.Received(1); n != 1 {
		t.Fatalf("reqMktData sent %d times on the first connection, want 1", n)
	}

	srv.DropConnection()
	<-connected
	roundTrip()
	if n := srv.Received(1); n != 2 {
		t.Fatalf("reqMktData sent %d times after the reconnect, want 2", n)
	}
}

func TestSubscriptionsRestoredAfterReconnect(t *testing.T) {
	srv := startFake(t)
	ib := New()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := DefaultReconnectConfig()
	cfg.RetryDelay = 20 * time.Millisecond
	cfg.ProbeInterval = 0
	cfg.SyncOrders = false
	connected := make(chan struct{}, 4)
	go ib.ConnectWithReconnect(ctx, "127.0.0.1", srv.Port(), e2eClientID, cfg, func() { connected <- struct{}{} })
	<-connected

	if err := ib.ReqMarketDataType(MarketDataDelayed); err != nil {
		t.Fatal(err)
	}
	tk, err := ib.ReqMktData(aaplE2E(), "233", false, false)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := ib.ReqRealTimeBars(aaplE2E(), 5, "TRADES", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := ib.ReqPnL("", ""); err != nil {
		t.Fatal(err)
	}
	oldRt := rt.ReqID
	waitFor(t, "requests", func() bool { return srv.Received(1) == 1 && srv.Received(50) == 1 && srv.Received(92) == 1 })

	srv.DropConnection()
	<-connected
	waitFor(t, "restored requests", func() bool {
		return srv.Received(1) == 2 && srv.Received(50) == 2 && srv.Received(92) == 2 && srv.Received(59) == 2
	})
	req := srv.LastRequest(1)
	newID := req[2]
	if req[16] != "233" {
		t.Fatalf("generic ticks not restored: %v", req)
	}
	// Ticks for the new request id update the same Ticker object.
	srv.Handle(49, func([]string) [][]byte {
		return [][]byte{fakegw.Msg(1, 6, newID, 4, 123.45, 1, 0), fakegw.Msg(49, 1, 1795753114)}
	})
	ctx2, cancel2 := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel2()
	if _, err := ib.ReqCurrentTime(ctx2); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "tick on restored subscription", func() bool { return tk.Snapshot().Last == 123.45 })
	if rt.ReqID == oldRt {
		t.Fatal("bar list request id not updated")
	}

	ib.CancelMktData(aaplE2E())
	ib.CancelRealTimeBars(rt)
	ib.CancelPnL("", "")
	waitFor(t, "cancels", func() bool { return srv.Received(2) == 1 && srv.Received(51) == 1 && srv.Received(93) == 1 })
	ib.subsMu.Lock()
	n := len(ib.subs)
	ib.subsMu.Unlock()
	if n != 0 {
		t.Fatalf("%d subscriptions left", n)
	}
}

// An application may hold a ticker's or bar list's read lock while calling
// Cancel*. The restore after a reconnect must not wait for that lock while
// holding the lock Cancel* needs.
func TestCancelWhileHoldingReadLocksDuringRestore(t *testing.T) {
	srv := startFake(t)
	ib := New()
	connected := startReconnecting(t, srv, ib)
	bars, err := ib.ReqRealTimeBars(aaplE2E(), 5, "TRADES", false)
	if err != nil {
		t.Fatal(err)
	}
	depthCon := msftE2E()
	tk, err := ib.ReqMktDepth(depthCon, 5, false)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "requests", func() bool { return srv.Received(50) == 1 && srv.Received(10) == 1 })

	bars.RLock()
	tk.RLock()
	srv.DropConnection()
	waitFor(t, "re-sent requests", func() bool { return srv.Received(50) == 2 && srv.Received(10) == 2 })
	done := make(chan struct{})
	go func() {
		ib.CancelRealTimeBars(bars)
		ib.CancelMktDepth(depthCon, false)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Cancel* blocked while the caller holds read locks (lock cycle with the restore)")
	}
	tk.RUnlock()
	bars.RUnlock()
	waitConnected(t, connected)
	waitFor(t, "cancels", func() bool { return srv.Received(51) == 1 && srv.Received(11) == 1 })
	if n := numSubs(ib); n != 0 {
		t.Fatalf("%d subscriptions left", n)
	}
}

// A cancel racing with a stalled initial send must reach TWS after the
// request, never before it.
func TestCancelWaitsForInitialSend(t *testing.T) {
	ib := newTestIB()
	ib.connEpoch.Store(1)
	var mu sync.Mutex
	var events []string
	record := func(e string) { mu.Lock(); events = append(events, e); mu.Unlock() }
	entered, release := make(chan struct{}), make(chan struct{})
	con := aaplE2E()
	s := &subscription{
		kind: subMktData, con: con,
		send:   func(int64) error { close(entered); <-release; record("start"); return nil },
		cancel: func(int64) error { record("cancel"); return nil },
	}
	started := make(chan error, 1)
	go func() { _, err := ib.startSub(s); started <- err }()
	<-entered
	cancelled := make(chan bool, 1)
	go func() { cancelled <- ib.endSubByContract(subMktData, "", con) }()
	time.Sleep(20 * time.Millisecond) // the cancel is now waiting for the send
	close(release)
	if err := <-started; err != nil {
		t.Fatal(err)
	}
	if !<-cancelled {
		t.Fatal("cancel found no subscription")
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(events, []string{"start", "cancel"}) {
		t.Fatalf("events = %v, want [start cancel]", events)
	}
	if n := numSubs(ib); n != 0 {
		t.Fatalf("%d subscriptions left", n)
	}
}

// Requests made from a ConnectedEvent handler before the restore, and
// concurrent requests, share the contract's one ticker.
func TestOneTickerPerContractAcrossReconnect(t *testing.T) {
	srv := startFake(t)
	ib := New()
	var conns atomic.Int32
	second := make(chan *market.Ticker, 1)
	ib.ConnectedEvent.Subscribe(func(struct{}) {
		if conns.Add(1) == 2 {
			tk, err := ib.ReqTickByTickData(aaplE2E(), TickByTickBidAsk, 0, false)
			if err != nil {
				t.Error(err)
			}
			second <- tk
		}
	})
	connected := startReconnecting(t, srv, ib)
	first, err := ib.ReqMktData(aaplE2E(), "", false, false)
	if err != nil {
		t.Fatal(err)
	}
	srv.DropConnection()
	waitConnected(t, connected)
	if tk := <-second; tk != first {
		t.Fatal("tick-by-tick request after the reconnect got a second ticker")
	}
	ib.state.Mu.RLock()
	n := len(ib.state.ReqID2Ticker)
	for id, tk := range ib.state.ReqID2Ticker {
		if tk != first {
			t.Errorf("request %d updates another ticker", id)
		}
	}
	if ib.state.Tickers[aaplE2E().Key()] != first {
		t.Error("contract index lost the ticker")
	}
	ib.state.Mu.RUnlock()
	if n != 2 {
		t.Fatalf("%d ticker requests, want the restored market data and the tick-by-tick", n)
	}

	var wg sync.WaitGroup
	got := make([]*market.Ticker, 8)
	for i := range got {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			got[i], _ = ib.ReqMktData(msftE2E(), "", false, false)
		}(i)
	}
	wg.Wait()
	for _, tk := range got {
		if tk == nil || tk != got[0] {
			t.Fatal("concurrent requests for one contract got different tickers")
		}
	}
}

func TestDisconnectForgetsPnLAndFailedSnapshots(t *testing.T) {
	srv := startFake(t)
	srv.Handle(1, func(req []string) [][]byte {
		return [][]byte{fakegw.Msg(4, 2, req[2], 354, "Requested market data is not subscribed.", "")}
	})
	ib := connectFake(t, srv)
	if _, err := ib.ReqMktData(aaplE2E(), "", true, false); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "snapshot failure released", func() bool {
		ib.state.Mu.RLock()
		defer ib.state.Mu.RUnlock()
		return len(ib.state.ReqID2Ticker) == 0 && srv.Received(1) == 1
	})
	if err := ib.ReqPnL("", ""); err != nil {
		t.Fatal(err)
	}
	ib.Disconnect()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	<-srv.Connected()
	if err := ib.Connect(ctx, "127.0.0.1", srv.Port(), e2eClientID); err != nil {
		t.Fatal(err)
	}
	<-srv.Connected()
	if err := ib.ReqPnL("", ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "PnL re-requested after Disconnect", func() bool { return srv.Received(92) == 2 })
}
