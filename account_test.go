package ibgo

// Tests for account data: positions, account values and summaries, account
// updates and the portfolio (including across reconnects), and PnL.

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kevinzhao-dev/go-ib-async/account"
	"github.com/kevinzhao-dev/go-ib-async/internal/fakegw"
	"github.com/kevinzhao-dev/go-ib-async/protocol"
)

func TestIBPositionEvent(t *testing.T) {
	srv := newMockTWSServer(t, func(conn net.Conn) {
		// Wait for reqPositions message
		hdr := make([]byte, 4)
		conn.Read(hdr)
		msgLen := binary.BigEndian.Uint32(hdr)
		buf := make([]byte, msgLen)
		conn.Read(buf)

		// Send position (msgId=61)
		sendMsg(conn, "61\x001\x00DU123456\x00265598\x00AAPL\x00STK\x00\x000\x00\x00\x00SMART\x00USD\x00AAPL\x00NMS\x00100\x00150.5\x00")
		// Send positionEnd (msgId=62)
		sendMsg(conn, "62\x001\x00")
		time.Sleep(100 * time.Millisecond)
	})
	defer srv.close()

	ib := New()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err := ib.Connect(ctx, "127.0.0.1", srv.port(), 1)
	if err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	defer ib.Disconnect()

	positions, err := ib.ReqPositions(ctx)
	if err != nil {
		t.Fatalf("ReqPositions failed: %v", err)
	}

	if len(positions) != 1 {
		t.Fatalf("expected 1 position, got %d", len(positions))
	}
	if positions[0].Contract.Symbol != "AAPL" {
		t.Fatalf("symbol = %q, want AAPL", positions[0].Contract.Symbol)
	}
	if positions[0].Position != 100 {
		t.Fatalf("position = %g, want 100", positions[0].Position)
	}
}

func TestPositionsAcrossInterruptedReconnectDownload(t *testing.T) {
	srv := startFake(t)
	ib := New()
	connected := startReconnecting(t, srv, ib)
	position := func(acct string, qty float64) []byte {
		return fakegw.Msg(protocol.InMsgPosition, 3, acct, 265598, "AAPL", "STK", "", 0, "", "",
			"SMART", "USD", "AAPL", "NMS", qty, 90)
	}
	end := fakegw.Msg(protocol.InMsgPositionEnd, 1)
	srv.Handle(protocol.MsgReqPositions, func([]string) [][]byte {
		return [][]byte{position("DU1", 4), position("DU2", -2), end}
	})
	if pos, err := ib.ReqPositions(ctx5s(t)); err != nil || len(pos) != 2 {
		t.Fatalf("initial positions = %+v, err %v", pos, err)
	}

	srv.DropConnection()
	waitConnected(t, connected)
	srv.Handle(protocol.MsgReqPositions, func([]string) [][]byte {
		return [][]byte{position("DU2", -1.5)} // connection drops before positionEnd
	})
	seen := ib.PositionEvent.Once()
	ctx := ctx5s(t)
	pending := make(chan error, 1)
	go func() {
		_, err := ib.ReqPositions(ctx)
		pending <- err
	}()
	select {
	case <-seen:
	case <-ctx.Done():
		t.Fatal("no position row in partial download")
	}
	srv.DropConnection()
	if err := <-pending; !errors.Is(err, ErrDisconnected) {
		t.Fatalf("interrupted positions request: %v", err)
	}
	waitConnected(t, connected)
	if pos := ib.Positions(); len(pos) != 2 {
		t.Fatalf("incomplete download removed a cached position: %+v", pos)
	}

	// DU1 closed its AAPL position while disconnected. A fresh complete
	// snapshot only mentions DU2 even though both held the same conId.
	srv.Handle(protocol.MsgReqPositions, func([]string) [][]byte {
		return [][]byte{position("DU2", -1.5), end}
	})
	closed := make(chan string, 2)
	ib.PositionEvent.Subscribe(func(p *account.Position) {
		if p.Position == 0 {
			closed <- p.Account
		}
	})
	rep, err := ib.SyncOrders(ctx5s(t), SyncOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if pos := rep.Positions; len(pos) != 1 || pos[0].Account != "DU2" || pos[0].Position != -1.5 {
		t.Errorf("positions after complete sync: %+v", pos)
	}
	if pos := ib.Positions(); len(pos) != 1 || pos[0].Account != "DU2" || pos[0].Position != -1.5 {
		t.Errorf("cached positions after complete sync: %+v", pos)
	}
	select {
	case acct := <-closed:
		if acct != "DU1" {
			t.Errorf("removed position in account %s, want DU1", acct)
		}
	default:
		t.Error("position subscribers missed the offline close")
	}
}

func TestReqAccountSummaryCancelsSubscription(t *testing.T) {
	srv := startFake(t)
	srv.Handle(62, func(req []string) [][]byte {
		id := req[2]
		return [][]byte{
			fakegw.Msg(63, 1, id, "DU1", "NetLiquidation", "100000.50", "USD"),
			fakegw.Msg(63, 1, id, "DU1", "BuyingPower", "400000", "USD"),
			fakegw.Msg(64, 1, id),
		}
	})
	ib := connectFake(t, srv)
	vals, err := ib.ReqAccountSummary(ctx5s(t), "All", "NetLiquidation,BuyingPower")
	if err != nil {
		t.Fatal(err)
	}
	if len(vals) != 2 || vals[0].Tag != "NetLiquidation" || vals[0].Value != "100000.50" || vals[0].Account != "DU1" || vals[1].Currency != "USD" {
		t.Fatalf("values = %+v", vals)
	}
	waitFor(t, "cancelAccountSummary", func() bool { return srv.Received(63) == 1 })
	if req := srv.LastRequest(63); req[2] != srv.LastRequest(62)[2] {
		t.Fatalf("cancel for wrong request: %q vs %q", req, srv.LastRequest(62))
	}
}

// TWS has been seen answering one request with every row twice; the
// duplicates must not reach the caller (an agent summing values would
// double them).
func TestReqAccountSummaryDropsDuplicateRows(t *testing.T) {
	srv := startFake(t)
	srv.Handle(62, func(req []string) [][]byte {
		id := req[2]
		return [][]byte{
			fakegw.Msg(63, 1, id, "DU1", "NetLiquidation", "100", "USD"),
			fakegw.Msg(63, 1, id, "DU1", "Cushion", "0.5", ""),
			fakegw.Msg(63, 1, id, "DU1", "NetLiquidation", "101", "USD"),
			fakegw.Msg(63, 1, id, "DU1", "Cushion", "0.5", ""),
			fakegw.Msg(63, 1, id, "DU1", "NetLiquidation", "7", "EUR"), // other currency: kept
			fakegw.Msg(63, 1, id, "DU2", "NetLiquidation", "5", "USD"), // other account: kept
			fakegw.Msg(64, 1, id),
			fakegw.Msg(64, 1, id),
		}
	})
	ib := connectFake(t, srv)
	vals, err := ib.ReqAccountSummary(ctx5s(t), "All", "NetLiquidation,Cushion")
	if err != nil {
		t.Fatal(err)
	}
	if len(vals) != 4 || vals[0].Tag != "NetLiquidation" || vals[0].Value != "101" || vals[1].Tag != "Cushion" ||
		vals[2].Currency != "EUR" || vals[3].Account != "DU2" {
		t.Fatalf("values = %+v", vals)
	}
}

func TestAccountValuesAndPortfolio(t *testing.T) {
	ib := newTestIB()
	var events atomic.Int32
	ib.AccountValueEvent.Subscribe(func(*account.AccountValue) { events.Add(1) })

	dispatch(ib, "6", "2", "NetLiquidation", "100000", "USD", "DU1")
	dispatch(ib, "6", "2", "NetLiquidation", "100500", "USD", "DU1") // replaces
	dispatch(ib, "6", "2", "CashBalance", "5000", "USD", "DU1")
	dispatch(ib, "54", "1", "DU1") // accountDownloadEnd: no-op
	vals := ib.AccountValues()
	if len(vals) != 2 || events.Load() != 3 {
		t.Fatalf("values=%+v events=%d", vals, events.Load())
	}
	for _, v := range vals {
		if v.Tag == "NetLiquidation" && v.Value != "100500" {
			t.Fatalf("NetLiquidation = %s", v.Value)
		}
	}

	port := func(pos string) {
		dispatch(ib, "7", "8", "265598", "AAPL", "STK", "", "0", "", "", "NASDAQ", "USD", "AAPL", "NMS",
			pos, "175.5", "17550", "150.25", "2525", "10", "DU1")
	}
	port("100")
	items := ib.state.GetPortfolio("DU1")
	if len(items) != 1 {
		t.Fatalf("portfolio = %+v", items)
	}
	p := items[0]
	if p.Position != 100 || p.MarketPrice != 175.5 || p.MarketValue != 17550 || p.AverageCost != 150.25 || p.UnrealizedPNL != 2525 ||
		p.RealizedPNL != 10 || p.Contract.PrimaryExchange != "NASDAQ" || p.Contract.TradingClass != "NMS" {
		t.Fatalf("portfolio item = %+v", p)
	}
	port("0")
	if len(ib.state.GetPortfolio("DU1")) != 0 || len(ib.state.GetPortfolio("nobody")) != 0 {
		t.Fatal("flat portfolio item must be removed")
	}
}

func TestDefaultAccountNeedsSingleAccount(t *testing.T) {
	ib := newTestIB()
	if _, err := ib.defaultAccount(""); err == nil {
		t.Fatal("no managed accounts: expected error")
	}
	if a, err := ib.defaultAccount("U1"); err != nil || a != "U1" {
		t.Fatal("explicit account")
	}
	if err := ib.ReqPnL("", ""); err == nil {
		t.Fatal("ReqPnL without account must fail")
	}
	if err := ib.ReqPnLSingle("", "", 1); err == nil {
		t.Fatal("ReqPnLSingle without account must fail")
	}
	if err := ib.ReqAccountUpdates(context.Background(), ""); err == nil {
		t.Fatal("ReqAccountUpdates without account must fail")
	}
	if err := ib.CancelAccountUpdates(""); err == nil {
		t.Fatal("CancelAccountUpdates without account must fail")
	}
}

func TestAccountUpdatesAndPnLSingleSubscriptions(t *testing.T) {
	srv := startFake(t)
	srv.Handle(6, func(req []string) [][]byte {
		if req[2] != "1" {
			return nil
		}
		return [][]byte{
			fakegw.Msg(6, 2, "NetLiquidation", "100000", "USD", req[3]),
			fakegw.Msg(7, 8, 815824257, "MES", "FUT", "20261218", 0, "0", "5", "CME", "USD", "MESZ6", "MES", 3, 7312.13, 109681.88, 36540.25, 60.13, 0.0, req[3]),
			fakegw.Msg(54, 1, req[3]),
		}
	})
	ib := connectFake(t, srv)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := ib.ReqAccountUpdates(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if req := srv.LastRequest(6); req[3] != "DU123456" {
		t.Fatalf("account not defaulted: %v", req)
	}
	if len(ib.Portfolio()) != 1 || len(ib.AccountValues()) != 1 {
		t.Fatalf("portfolio=%d values=%d", len(ib.Portfolio()), len(ib.AccountValues()))
	}
	if err := ib.CancelAccountUpdates(""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "unsubscribe", func() bool { r := srv.LastRequest(6); return len(r) > 2 && r[2] == "0" })

	if err := ib.ReqPnLSingle("", "", 815824257); err != nil {
		t.Fatal(err)
	}
	if err := ib.ReqPnLSingle("", "", 815824257); err != nil { // idempotent
		t.Fatal(err)
	}
	if len(ib.PnLSingles()) != 1 {
		t.Fatal("pnl single not registered")
	}
	ib.CancelPnLSingle("", "", 815824257)
	waitFor(t, "cancel pnl single", func() bool { return srv.Received(94) == 1 && srv.Received(95) == 1 })
	if len(ib.PnLSingles()) != 0 {
		t.Fatal("pnl single not removed")
	}
}

// Error 2101 (another client holds an account subscription) fails the
// pending ReqAccountUpdates instead of letting it time out.
func TestAccountUpdatesRejectedByTWS(t *testing.T) {
	srv := startFake(t)
	srv.Handle(6, func(req []string) [][]byte {
		if req[2] != "1" {
			return nil
		}
		return [][]byte{fakegw.Msg(4, 2, -1, 2101, "Unable to subscribe to account as the following clients are subscribed to a different account.", "")}
	})
	ib := connectFake(t, srv)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err := ib.ReqAccountUpdates(ctx, "")
	var ibe *IBError
	if !errors.As(err, &ibe) || ibe.Code != 2101 || ibe.IsWarning {
		t.Fatalf("err = %v, want error 2101", err)
	}
	ib.acctMu.Lock()
	defer ib.acctMu.Unlock()
	if ib.acctUpdates != nil {
		t.Fatal("rejected subscription is registered (would be re-sent after a reconnect)")
	}
}

// A cancel while the initial download is running ends the request and is
// not undone by the late accountDownloadEnd.
func TestCancelAccountUpdatesDuringDownload(t *testing.T) {
	srv := startFake(t)
	srv.Handle(6, func([]string) [][]byte { return nil }) // download never ends by itself
	ib := connectFake(t, srv)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	errc := make(chan error, 1)
	go func() { errc <- ib.ReqAccountUpdates(ctx, "") }()
	waitFor(t, "subscribe", func() bool { return srv.Received(6) == 1 })
	if err := ib.CancelAccountUpdates(""); err != nil {
		t.Fatal(err)
	}
	if err := <-errc; !errors.Is(err, ErrRequestCancelled) {
		t.Fatalf("ReqAccountUpdates err = %v, want ErrRequestCancelled", err)
	}
	srv.Handle(49, func([]string) [][]byte {
		return [][]byte{fakegw.Msg(54, 1, "DU123456"), fakegw.Msg(49, 1, 1795753114)}
	})
	roundTrip(t, ib)
	ib.acctMu.Lock()
	defer ib.acctMu.Unlock()
	if ib.acctUpdates != nil {
		t.Fatal("cancelled subscription registered again")
	}
}

// A position closed while disconnected is missing from the download after
// the reconnect: it must leave Portfolio() when that download ends.
func TestPortfolioReplacedByReconnectDownload(t *testing.T) {
	srv := startFake(t)
	var subscribes atomic.Int32
	srv.Handle(6, func(req []string) [][]byte {
		if req[2] != "1" {
			return nil
		}
		var out [][]byte
		if subscribes.Add(1) == 1 {
			out = append(out, fakegw.Msg(7, 8, 815824257, "MES", "FUT", "20261218", 0, "0", "5", "CME", "USD", "MESZ6", "MES", 3, 7312.13, 109681.88, 36540.25, 60.13, 0.0, req[3]))
		}
		return append(out, fakegw.Msg(54, 1, req[3]))
	})
	ib := New()
	connected := startReconnecting(t, srv, ib)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := ib.ReqAccountUpdates(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if n := len(ib.Portfolio()); n != 1 {
		t.Fatalf("portfolio = %d items, want 1", n)
	}
	var removed atomic.Pointer[account.PortfolioItem]
	ib.PortfolioEvent.Subscribe(func(it *account.PortfolioItem) {
		if it.Position == 0 {
			removed.Store(it)
		}
	})
	srv.DropConnection()
	waitConnected(t, connected)
	waitFor(t, "stale position removed", func() bool { return len(ib.Portfolio()) == 0 })
	if it := removed.Load(); it == nil || it.Contract.ConID != 815824257 {
		t.Fatalf("no PortfolioEvent for the removed position: %+v", it)
	}
}

func TestPnLAndPortfolioHandlers(t *testing.T) {
	ib := newTestIB()
	ib.client.SetServerVersion(178)
	key := pnlKey{account: "U1", modelCode: ""}
	ib.pnl[key] = &account.PnL{Account: "U1"}
	ib.state.ReqID2Subscriber[21] = key
	skey := pnlKey{account: "U1", conID: 815824257}
	ib.pnlSingle[skey] = &account.PnLSingle{Account: "U1", ConID: 815824257}
	ib.state.ReqID2Subscriber[22] = skey

	var pnlEvt atomic.Pointer[account.PnL]
	ib.PnLEvent.Subscribe(func(p *account.PnL) { pnlEvt.Store(p) })
	feedMsg(ib, "94|21|412.7500000000012|412.7500000000012|0.0")
	feedMsg(ib, "95|22|3|150.1259765625012|150.1259765625012|1.7976931348623157E308|109731.8759765625")

	p := ib.PnL()
	if len(p) != 1 || p[0].DailyPnL != 412.7500000000012 || p[0].RealizedPnL != 0 || pnlEvt.Load() == nil {
		t.Fatalf("pnl = %+v", p)
	}
	s := ib.PnLSingles()
	if len(s) != 1 || s[0].Position != 3 || s[0].Value != 109731.8759765625 || !math.IsNaN(s[0].RealizedPnL) {
		t.Fatalf("pnl single = %+v", s)
	}

	var portEvt atomic.Int32
	ib.PortfolioEvent.Subscribe(func(*account.PortfolioItem) { portEvt.Add(1) })
	feedMsg(ib, "7|8|815824257|MES|FUT|20261218|0|0|5|CME|USD|MESZ6|MES|3|7312.1250977|109681.88|36540.25|60.13|0.0|U1")
	port := ib.Portfolio()
	if len(port) != 1 || port[0].Position != 3 || port[0].MarketValue != 109681.88 || port[0].Contract.LocalSymbol != "MESZ6" || portEvt.Load() != 1 {
		t.Fatalf("portfolio = %+v", port)
	}
}
