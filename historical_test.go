package ibgo

// Tests for historical data: bars (one-off and keepUpToDate) and historical
// ticks.

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kevinzhao-dev/go-ib-async/contract"
	"github.com/kevinzhao-dev/go-ib-async/internal/fakegw"
	"github.com/kevinzhao-dev/go-ib-async/market"
)

func TestReqHistoricalData(t *testing.T) {
	srv := startFake(t)
	srv.Handle(20, func(req []string) [][]byte {
		return [][]byte{fakegw.Msg(17, req[1], "20231019 09:30:00", "20231019 16:00:00", 2,
			"20231019 09:30:00 US/Eastern", 174.5, 175.0, 174.0, 174.8, 1200.5, 174.6, 300,
			"20231019 10:30:00 US/Eastern", 174.8, 176.0, 174.7, 175.9, 900.0, 175.4, 250)}
	})
	ib := connectFake(t, srv)

	bars, err := ib.ReqHistoricalData(ctx5s(t), aaplE2E(), "", "1 D", "1 hour", "TRADES", true, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(bars) != 2 {
		t.Fatalf("bars = %d", len(bars))
	}
	b := bars[0]
	ny, _ := time.LoadLocation("America/New_York")
	if !b.Date.Equal(time.Date(2023, 10, 19, 9, 30, 0, 0, ny)) {
		t.Fatalf("bar date = %v (intraday dates with zone must parse)", b.Date)
	}
	if b.Open != 174.5 || b.High != 175 || b.Low != 174 || b.Close != 174.8 || b.Volume != 1200.5 || b.Average != 174.6 || b.BarCount != 300 {
		t.Fatalf("bar = %+v", b)
	}
}

func TestReqHistoricalDataCancelledOnTimeout(t *testing.T) {
	srv := startFake(t)
	srv.Handle(20, func([]string) [][]byte { return nil }) // never answers
	ib := connectFake(t, srv)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := ib.ReqHistoricalData(ctx, aaplE2E(), "", "1 D", "1 hour", "TRADES", true, 1)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	waitFor(t, "cancelHistoricalData", func() bool { return srv.Received(25) == 1 })
	if ib.state.Requests.Len() != 0 {
		t.Fatal("timed-out request must be removed")
	}
}

func TestHistoricalDataUpdateAppendsBar(t *testing.T) {
	ib := newTestIB()
	bdl := &market.BarDataList{ReqID: 3}
	ib.state.ReqID2Subscriber[3] = bdl
	var got atomic.Int32
	bdl.UpdateEvent.Subscribe(func(*market.BarDataList) { got.Add(1) })

	// historicalDataUpdate: reqId, barCount, date, open, close, high, low, average, volume
	dispatch(ib, "90", "3", "12", "1697722200", "10", "11", "12", "9", "10.5", "1000")
	dispatch(ib, "90", "77", "1", "1697722200", "1", "1", "1", "1", "1", "1") // unknown subscriber
	if len(bdl.Bars) != 1 || got.Load() != 1 {
		t.Fatalf("bars=%d events=%d", len(bdl.Bars), got.Load())
	}
	b := bdl.Bars[0]
	if b.BarCount != 12 || b.Open != 10 || b.Close != 11 || b.High != 12 || b.Low != 9 || b.Average != 10.5 || b.Volume != 1000 ||
		!b.Date.Equal(time.Unix(1697722200, 0)) {
		t.Fatalf("bar = %+v", b)
	}
}

func TestHistoricalDataStream(t *testing.T) {
	srv := startFake(t)
	srv.Handle(20, func(req []string) [][]byte {
		id := req[1]
		return [][]byte{
			fakegw.Msg(17, id, "20261126 22:58:41 US/Eastern", "20261126 23:28:41 US/Eastern", 2,
				"20261126 22:58:00 US/Eastern", 1.0976, 1.09765, 1.0976, 1.0976, -1, -1, -1,
				"20261126 22:59:00 US/Eastern", 1.0976, 1.09765, 1.0976, 1.09765, -1, -1, -1),
			fakegw.Msg(90, id, -1, "20261126 22:59:00 US/Eastern", 1.0976, 1.09765, 1.09765, 1.0976, -1, -1), // same as last: no event
			fakegw.Msg(90, id, -1, "20261126 22:59:00 US/Eastern", 1.0976, 1.0977, 1.0977, 1.0976, -1, -1),   // revise last
			fakegw.Msg(90, id, -1, "20261126 23:00:00 US/Eastern", 1.0977, 1.0978, 1.0978, 1.0977, -1, -1),   // new bar
			fakegw.Msg(90, id, -1, "20261126 22:58:00 US/Eastern", 1, 1, 1, 1, -1, -1),                       // stale: ignored
		}
	})
	ib := connectFake(t, srv)
	var revised, added atomic.Int32
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	fx := &contract.Contract{ConID: 12087792, Symbol: "EUR", SecType: "CASH", Exchange: "IDEALPRO", Currency: "USD"}
	bars, err := ib.ReqHistoricalDataStream(ctx, fx, "1800 S", "1 min", "MIDPOINT", false, 1)
	if err != nil {
		t.Fatal(err)
	}
	bars.UpdateEvent.Subscribe(func(b *market.BarDataList) {
		if b.NewBar {
			added.Add(1)
		} else {
			revised.Add(1)
		}
	})
	if req := srv.LastRequest(20); req[len(req)-3] != "1" {
		t.Fatalf("keepUpToDate flag not sent: %v", req)
	}
	waitFor(t, "3 bars", func() bool { return len(bars.Snapshot()) == 3 })
	b := bars.Snapshot()
	if b[1].Close != 1.0977 || b[2].Close != 1.0978 {
		t.Fatalf("bars = %+v", b)
	}
	ib.CancelHistoricalData(bars)
	waitFor(t, "cancel", func() bool { return srv.Received(25) == 1 })
}

func TestHistoricalTicksDecoding(t *testing.T) {
	ib := newTestIB()
	ch := ib.state.StartReq(18, nil)
	feedMsg(ib, "98|18|2|1795640339|2|355.86|19|NASDAQ| F I|1795640339|0|355.85|40|BATS| F  |0")
	feedMsg(ib, "98|18|1|1795640340|1|355.84|5|ARCA||1")
	res := <-ch
	items := resultItems(res.Value)
	if len(items) != 3 {
		t.Fatalf("items = %d", len(items))
	}
	l0 := items[0].(market.HistoricalTickLast)
	if l0.Price != 355.86 || l0.Size != 19 || l0.Exchange != "NASDAQ" || l0.SpecialConditions != " F I" || !l0.TickAttribLast.Unreported || l0.TickAttribLast.PastLimit {
		t.Fatalf("tick 0 = %+v", l0)
	}
	if !items[2].(market.HistoricalTickLast).TickAttribLast.PastLimit {
		t.Fatal("past limit bit")
	}

	ch = ib.state.StartReq(20, nil)
	feedMsg(ib, "97|20|1|1795640334|1|1.09763|1.09766|1000000|9500000|1")
	ba := resultItems((<-ch).Value)[0].(market.HistoricalTickBidAsk)
	if ba.PriceBid != 1.09763 || ba.PriceAsk != 1.09766 || ba.SizeBid != 1e6 || ba.SizeAsk != 9.5e6 || !ba.TickAttribBidAsk.AskPastHigh {
		t.Fatalf("bid/ask tick = %+v", ba)
	}

	ch = ib.state.StartReq(19, nil)
	feedMsg(ib, "96|19|2|1795640303|0|1.097625|0|1795640304|0|1.09762|0|1")
	mid := resultItems((<-ch).Value)
	if len(mid) != 2 || mid[1].(market.HistoricalTick).Price != 1.09762 || mid[0].(market.HistoricalTick).Time.Unix() != 1795640303 {
		t.Fatalf("midpoint ticks = %+v", mid)
	}
}

func TestReqHistoricalTicksOverWire(t *testing.T) {
	srv := startFake(t)
	srv.Handle(96, func(req []string) [][]byte {
		id := req[1]
		switch req[len(req)-4] {
		case "BID_ASK":
			return [][]byte{fakegw.Msg(97, id, 1, 1795640334, 0, 1.09763, 1.09766, 1000000, 9500000, 1)}
		case "MIDPOINT":
			return [][]byte{fakegw.Msg(96, id, 1, 1795640303, 0, 1.097625, 0, 1)}
		default:
			return [][]byte{
				fakegw.Msg(98, id, 1, 1795640339, 2, 355.86, 19, "NASDAQ", " F I", 0),
				fakegw.Msg(98, id, 1, 1795640340, 0, 355.85, 40, "BATS", "", 1),
			}
		}
	})
	srv.Handle(9, func(req []string) [][]byte { return [][]byte{fakegw.Msg(4, 2, req[2], 162, "no permissions", "")} })
	ib := connectFake(t, srv)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ht, err := ib.ReqHistoricalTicks(ctx, aaplE2E(), "", "20261125 15:59:00 US/Eastern", 100, "TRADES", true, false)
	if err != nil || len(ht.Last) != 2 || ht.Last[1].Exchange != "BATS" {
		t.Fatalf("last ticks = %+v err=%v", ht, err)
	}
	if _, err := ib.ReqHistoricalTicks(ctx, aaplE2E(), "", "", 10, "BID_ASK", true, false); err == nil {
		t.Fatal("missing start/end accepted")
	}
	ht, err = ib.ReqHistoricalTicks(ctx, aaplE2E(), "20261125 09:30:00 US/Eastern", "", 10, "BID_ASK", true, false)
	if err != nil || len(ht.BidAsk) != 1 {
		t.Fatalf("bid/ask = %+v err=%v", ht, err)
	}
	ht, err = ib.ReqHistoricalTicks(ctx, aaplE2E(), "", "20261125-20:59:00", 10, "MIDPOINT", true, false)
	if err != nil || len(ht.MidPoint) != 1 {
		t.Fatalf("midpoint = %+v err=%v", ht, err)
	}
	// QualifyContracts passes non-200 errors through.
	err = ib.QualifyContracts(ctx, contract.Stock("X", "SMART", "USD"))
	var qe *QualifyError
	if !errors.As(err, &qe) || !strings.Contains(qe.Error(), "no permissions") {
		t.Fatalf("err = %v", err)
	}
}
