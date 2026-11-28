package ibgo

// Tests for ticks.go: inbound tick messages (price, size, string, generic,
// option computation, EFP, tick-by-tick, depth) and how they update a Ticker
// and fire its events.

import (
	"math"
	"reflect"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kevinzhao-dev/go-ib-async/contract"
	"github.com/kevinzhao-dev/go-ib-async/internal/state"
	"github.com/kevinzhao-dev/go-ib-async/market"
	"github.com/kevinzhao-dev/go-ib-async/protocol"
)

func setupTickerIB() (*IB, *market.Ticker) {
	ib := New()
	ib.client.SetServerVersion(178)

	c := contract.Stock("AAPL", "SMART", "USD")
	c.ConID = 265598
	ticker := market.NewTicker(c)

	ib.state.ReqID2Ticker[1] = ticker
	return ib, ticker
}

func newTickerReq(ib *IB, reqID int64, con *contract.Contract) *market.Ticker {
	tk := market.NewTicker(con)
	ib.registerTickerReq(reqID, con, tk)
	return tk
}

func TestTickMessagesUpdateTicker(t *testing.T) {
	ib := newTestIB()
	tk := market.NewTicker(aaplE2E())
	ib.state.ReqID2Ticker[5] = tk

	var updates, pendingBatches atomic.Int32
	tk.UpdateEvent.Subscribe(func(*market.Ticker) { updates.Add(1) })
	ib.PendingTickersEvent.Subscribe(func(ts []*market.Ticker) {
		if len(ts) == 1 && ts[0] == tk {
			pendingBatches.Add(1)
		}
	})

	ib.client.OnDataArrived()
	dispatch(ib, "1", "6", "5", "1", "150.25", "100", "0") // bid
	dispatch(ib, "1", "6", "5", "1", "150.30", "120", "0") // bid again
	dispatch(ib, "1", "6", "5", "2", "150.35", "90", "0")  // ask
	dispatch(ib, "1", "6", "5", "4", "150.32", "10", "0")  // last
	dispatch(ib, "1", "6", "5", "6", "151.00", "0", "0")   // high (price map)
	dispatch(ib, "1", "6", "5", "66", "149.90", "5", "0")  // delayed bid
	dispatch(ib, "2", "6", "5", "0", "130")                // bid size
	dispatch(ib, "2", "6", "5", "3", "95")                 // ask size
	dispatch(ib, "2", "6", "5", "5", "12")                 // last size
	dispatch(ib, "2", "6", "5", "8", "123456")             // volume (size map)
	dispatch(ib, "45", "6", "5", "49", "1")                // halted (generic)
	dispatch(ib, "46", "6", "5", "32", "QZ")               // bid exchange (string map)
	dispatch(ib, "58", "1", "5", "3")                      // delayed market data
	dispatch(ib, "1", "6", "999", "1", "1", "1", "0")      // unknown ticker: ignored
	dispatch(ib, "2", "6", "999", "0", "1")
	dispatch(ib, "45", "6", "999", "49", "1")
	dispatch(ib, "46", "6", "999", "32", "x")

	if tk.Bid != 149.90 || tk.PrevBid != 150.30 || tk.BidSize != 130 || tk.PrevBidSize != 5 {
		t.Fatalf("bid %g prev %g size %g prevSize %g", tk.Bid, tk.PrevBid, tk.BidSize, tk.PrevBidSize)
	}
	if tk.Ask != 150.35 || tk.AskSize != 95 || tk.PrevAskSize != 90 {
		t.Fatalf("ask %g size %g prev %g", tk.Ask, tk.AskSize, tk.PrevAskSize)
	}
	if tk.Last != 150.32 || tk.LastSize != 12 || tk.PrevLastSize != 10 {
		t.Fatalf("last %g size %g prev %g", tk.Last, tk.LastSize, tk.PrevLastSize)
	}
	if tk.High != 151 || tk.Volume != 123456 || tk.Halted != 1 || tk.BidExchange != "QZ" || tk.MarketDataType != 3 {
		t.Fatalf("high %g vol %g halted %g bidEx %q mdt %d", tk.High, tk.Volume, tk.Halted, tk.BidExchange, tk.MarketDataType)
	}
	if len(ib.state.GetPendingTickers()) != 1 {
		t.Fatal("ticker must be pending until the batch is processed")
	}

	ib.client.OnDataProcessed()
	if updates.Load() != 1 || pendingBatches.Load() != 1 {
		t.Fatalf("updates=%d pending batches=%d, want 1/1", updates.Load(), pendingBatches.Load())
	}
	if len(ib.state.GetPendingTickers()) != 0 || tk.Time.IsZero() {
		t.Fatal("pending tickers must be cleared and stamped")
	}
}

// TWS sends an empty price for a field it has no value for (captured from a
// live Gateway: "1|6|2|9||0|0", the close of an SPX snapshot). Like ib_async
// the message is dropped: it neither reads as a price of 0 nor overwrites a
// real price.
func TestTickPriceEmptyPriceIgnored(t *testing.T) {
	ib := newTestIB()
	tk := market.NewTicker(aaplE2E())
	ib.state.ReqID2Ticker[5] = tk
	var updates atomic.Int32
	tk.UpdateEvent.Subscribe(func(*market.Ticker) { updates.Add(1) })

	ib.client.OnDataArrived()
	dispatch(ib, "1", "6", "5", "9", "7182.78", "0", "0") // close
	dispatch(ib, "1", "6", "5", "4", "7183.5", "1", "0")  // last
	if n := len(tk.Ticks); n != 2 {
		t.Fatalf("setup: %d ticks in the batch, want 2", n)
	}
	ib.client.OnDataProcessed()
	if tk.Close != 7182.78 || tk.Last != 7183.5 || updates.Load() != 1 {
		t.Fatalf("setup: close %g last %g updates %d", tk.Close, tk.Last, updates.Load())
	}

	ib.client.OnDataArrived()
	dispatch(ib, "1", "6", "5", "9", "", "0", "0") // close without a value
	dispatch(ib, "1", "6", "5", "4", "", "", "0")  // last and size without a value
	dispatch(ib, "1", "6", "5", "1", "", "", "0")  // bid without a value (index stream)
	dispatch(ib, "1", "6", "5", "2")               // truncated: no price field at all
	if n, p := len(tk.Ticks), len(ib.state.GetPendingTickers()); n != 0 || p != 0 {
		t.Fatalf("dropped messages must not add ticks (%d) or mark the ticker pending (%d)", n, p)
	}
	ib.client.OnDataProcessed()
	if tk.Close != 7182.78 || tk.Last != 7183.5 || tk.LastSize != 1 {
		t.Fatalf("empty price overwrote: close %g last %g lastSize %g", tk.Close, tk.Last, tk.LastSize)
	}
	if !math.IsNaN(tk.Bid) || !math.IsNaN(tk.BidSize) || !math.IsNaN(tk.Ask) || !math.IsNaN(tk.PrevLast) {
		t.Fatalf("empty price must leave fields unset: bid %g size %g ask %g prevLast %g", tk.Bid, tk.BidSize, tk.Ask, tk.PrevLast)
	}
	if updates.Load() != 1 {
		t.Fatalf("dropped messages fired %d more updates", updates.Load()-1)
	}
}

// Every tick map entry must name a real Ticker field that the setter handles.
func TestTickMapsMapToTickerFields(t *testing.T) {
	check := func(name string, m map[int]string, set func(*market.Ticker, string), want func(reflect.Value) bool) {
		for tickType, field := range m {
			tk := market.NewTicker(nil)
			set(tk, field)
			v := reflect.ValueOf(tk).Elem().FieldByName(field)
			if !v.IsValid() {
				t.Errorf("%s[%d] = %q: no such Ticker field", name, tickType, field)
				continue
			}
			if !want(v) {
				t.Errorf("%s[%d] = %q: setter does not handle the field", name, tickType, field)
			}
		}
	}
	isFloat42 := func(v reflect.Value) bool { return v.Kind() == reflect.Float64 && v.Float() == 42 }
	setFloat := func(tk *market.Ticker, f string) { setTickerFloat(tk, f, 42) }
	check("PriceTickMap", state.PriceTickMap, setFloat, isFloat42)
	check("SizeTickMap", state.SizeTickMap, setFloat, isFloat42)
	check("GenericTickMap", state.GenericTickMap, setFloat, isFloat42)
	check("StringTickMap", state.StringTickMap, func(tk *market.Ticker, f string) { setTickerString(tk, f, "x") },
		func(v reflect.Value) bool { return v.Kind() == reflect.String && v.String() == "x" })

	// The special-cased bid/ask/last names must work through the setter too.
	tk := market.NewTicker(nil)
	for _, f := range []string{"Bid", "Ask", "Last", "BidSize", "AskSize", "LastSize", "VWAP"} {
		setTickerFloat(tk, f, 7)
		if reflect.ValueOf(tk).Elem().FieldByName(f).Float() != 7 {
			t.Errorf("setTickerFloat(%q) not handled", f)
		}
	}
	setTickerFloat(tk, "NoSuchField", 1) // must be a no-op
	setTickerString(tk, "NoSuchField", "x")
}

func TestTickStringTimestamp(t *testing.T) {
	ib, ticker := setupTickerIB()

	// tickType 45 = lastTimestamp
	fields := []string{"46", "1", "1", "45", "1704067200"}
	r := protocol.NewFieldReader(fields)
	r.Skip(1)
	ib.handleTickString(r)

	if ticker.LastTimestamp.IsZero() {
		t.Fatal("LastTimestamp should be set")
	}
	if ticker.LastTimestamp.Unix() != 1704067200 {
		t.Fatalf("LastTimestamp = %v, want 1704067200", ticker.LastTimestamp.Unix())
	}
}

func TestTickStringTimestampZero(t *testing.T) {
	ib, ticker := setupTickerIB()

	// tickType 45 with value "0" should NOT set timestamp
	fields := []string{"46", "1", "1", "45", "0"}
	r := protocol.NewFieldReader(fields)
	r.Skip(1)
	ib.handleTickString(r)

	if !ticker.LastTimestamp.IsZero() {
		t.Fatal("LastTimestamp should remain zero for value '0'")
	}
}

func TestTickStringRTVolume(t *testing.T) {
	ib, ticker := setupTickerIB()

	// tickType 48 = RT Volume
	// Format: price;size;ms;volume;vwap;single
	fields := []string{"46", "1", "1", "48", "150.50;100;1704067200000;50000;150.25;true"}
	r := protocol.NewFieldReader(fields)
	r.Skip(1)
	ib.handleTickString(r)

	if ticker.Last != 150.50 {
		t.Fatalf("Last = %g, want 150.50", ticker.Last)
	}
	if ticker.LastSize != 100 {
		t.Fatalf("LastSize = %g, want 100", ticker.LastSize)
	}
	if ticker.RTVolume != 50000 {
		t.Fatalf("RTVolume = %g, want 50000", ticker.RTVolume)
	}
	if ticker.VWAP != 150.25 {
		t.Fatalf("VWAP = %g, want 150.25", ticker.VWAP)
	}
	if ticker.RTTime.IsZero() {
		t.Fatal("RTTime should be set")
	}
	if len(ticker.Ticks) != 1 {
		t.Fatalf("should have 1 tick, got %d", len(ticker.Ticks))
	}
}

func TestTickStringDividends(t *testing.T) {
	ib, ticker := setupTickerIB()

	// tickType 59 = dividends
	fields := []string{"46", "1", "1", "59", "0.83,0.92,20260219,0.23"}
	r := protocol.NewFieldReader(fields)
	r.Skip(1)
	ib.handleTickString(r)

	if ticker.Dividends == nil {
		t.Fatal("Dividends should be set")
	}
	if *ticker.Dividends.Past12Months != 0.83 {
		t.Fatalf("Past12Months = %g, want 0.83", *ticker.Dividends.Past12Months)
	}
	if *ticker.Dividends.Next12Months != 0.92 {
		t.Fatalf("Next12Months = %g, want 0.92", *ticker.Dividends.Next12Months)
	}
	if ticker.Dividends.NextDate != "20260219" {
		t.Fatalf("NextDate = %q, want 20260219", ticker.Dividends.NextDate)
	}
	if *ticker.Dividends.NextAmount != 0.23 {
		t.Fatalf("NextAmount = %g, want 0.23", *ticker.Dividends.NextAmount)
	}
}

func TestTickStringFundamentalRatios(t *testing.T) {
	ib, ticker := setupTickerIB()

	fields := []string{"46", "1", "1", "47", "PE=25.5;EPS=6.12;YIELD=0.55"}
	r := protocol.NewFieldReader(fields)
	r.Skip(1)
	ib.handleTickString(r)

	if ticker.FundamentalRatios == nil {
		t.Fatal("FundamentalRatios should be set")
	}
	if ticker.FundamentalRatios["PE"] != "25.5" {
		t.Fatalf("PE = %q, want 25.5", ticker.FundamentalRatios["PE"])
	}
	if ticker.FundamentalRatios["EPS"] != "6.12" {
		t.Fatalf("EPS = %q, want 6.12", ticker.FundamentalRatios["EPS"])
	}
}

func TestTickStringSimpleString(t *testing.T) {
	ib, ticker := setupTickerIB()

	// tickType 84 = lastExchange
	fields := []string{"46", "1", "1", "84", "NASDAQ"}
	r := protocol.NewFieldReader(fields)
	r.Skip(1)
	ib.handleTickString(r)

	if ticker.LastExchange != "NASDAQ" {
		t.Fatalf("LastExchange = %q, want NASDAQ", ticker.LastExchange)
	}
}

func TestTickReqParamsAndGreeks(t *testing.T) {
	ib := newTestIB()
	opt := &contract.Contract{ConID: 945700537, Symbol: "AAPL", SecType: "OPT"}
	tk := newTickerReq(ib, 15, opt)

	feedMsg(ib, "81|15|0.01|c70003|0")
	feedMsg(ib, "21|15|83|0|0.23814440180248647|0.5402742436003877|5.201084149220854|0.0|0.03390775812618169|0.1955261139009492|-0.3672632233709878|355.75")
	feedMsg(ib, "21|15|80|0|-1|-2|-1|0.0|-2|-2|-2|355.07")

	d := tk.Snapshot()
	if d.MinTick != 0.01 || d.BboExchange != "c70003" || d.SnapshotPermissions != 0 {
		t.Fatalf("tickReqParams: minTick=%v bbo=%q perms=%d", d.MinTick, d.BboExchange, d.SnapshotPermissions)
	}
	m := d.ModelGreeks
	if m == nil || *m.ImpliedVol != 0.23814440180248647 || *m.Delta != 0.5402742436003877 ||
		*m.OptPrice != 5.201084149220854 || *m.PvDividend != 0 || *m.Gamma != 0.03390775812618169 ||
		*m.Vega != 0.1955261139009492 || *m.Theta != -0.3672632233709878 || *m.UndPrice != 355.75 {
		t.Fatalf("model greeks = %+v", m)
	}
	b := d.BidGreeks
	if b == nil || b.ImpliedVol != nil || b.Delta != nil || b.OptPrice != nil || b.Gamma != nil ||
		b.Vega != nil || b.Theta != nil || b.PvDividend == nil || *b.UndPrice != 355.07 {
		t.Fatalf("bid greeks sentinels not mapped to nil: %+v", b)
	}
}

func TestTickEFP(t *testing.T) {
	ib := newTestIB()
	tk := newTickerReq(ib, 3, &contract.Contract{ConID: 1, Symbol: "SPX", SecType: "IND"})
	feedMsg(ib, "47|6|3|38|12.5|12.50|4500.25|30|20261218|0.75|1.25")
	feedMsg(ib, "47|6|3|99|1|1|1|1||1|1") // unknown tick type: ignored
	d := tk.Snapshot()
	if d.BidEfp == nil || d.BidEfp.BasisPoints != 12.5 || d.BidEfp.ImpliedFuture != 4500.25 || d.BidEfp.HoldDays != 30 ||
		d.BidEfp.FutureLastTradeDate != "20261218" || d.BidEfp.DividendsToLastTradeDate != 1.25 {
		t.Fatalf("efp = %+v", d.BidEfp)
	}
}

func TestDelayedTicksAndSnapshotRelease(t *testing.T) {
	ib := newTestIB()
	es := &contract.Contract{ConID: 815824257, Symbol: "MES", SecType: "FUT"}
	tk := newTickerReq(ib, 14, es)
	ib.state.StartReq(14, es)
	ib.client.OnDataArrived()
	for _, m := range []string{
		"58|1|14|3",
		"1|6|14|66|7316.25|19|0",
		"1|6|14|67|7316.50|14|0",
		"1|6|14|68|7316.50|2|0",
		"46|6|14|88|1795753114",
		"1|6|14|72|7321.25|0|0",
		"1|6|14|73|7187.00|0|0",
		"2|6|14|74|532848",
		"1|6|14|75|7195.75|0|0",
		"1|6|14|76|7241.00|0|0",
	} {
		feedMsg(ib, m)
	}
	d := tk.Snapshot()
	if d.MarketDataType != 3 || d.Bid != 7316.25 || d.BidSize != 19 || d.Ask != 7316.5 || d.Last != 7316.5 ||
		d.High != 7321.25 || d.Low != 7187 || d.Volume != 532848 || d.Close != 7195.75 || d.Open != 7241 {
		t.Fatalf("delayed ticker = %+v", d)
	}
	if d.DelayedLastTimestamp.Unix() != 1795753114 || d.DelayedLastTimestamp.Location() != time.UTC {
		t.Fatalf("delayed last timestamp = %v", d.DelayedLastTimestamp)
	}
	if len(d.Ticks) != 8 {
		t.Fatalf("ticks in batch = %d, want 8", len(d.Ticks))
	}
	feedMsg(ib, "57|1|14")
	// Completed only after the batch is processed (its ticks are stamped
	// onto the ticker in OnDataProcessed).
	if ib.tickerFor(14) == nil || !ib.state.Requests.Has(14) {
		t.Fatal("snapshot completed before the end of its batch")
	}
	ib.client.OnDataProcessed()
	if ib.tickerFor(14) != nil || ib.state.Requests.Has(14) {
		t.Fatal("snapshot end must release the request")
	}
	if len(tk.Snapshot().Ticks) != 0 {
		t.Fatal("per-batch ticks not cleared")
	}
}

func TestTickByTickAndDepth(t *testing.T) {
	ib := newTestIB()
	fx := &contract.Contract{ConID: 12087792, Symbol: "EUR", SecType: "CASH"}
	tk := newTickerReq(ib, 25, fx)
	ib.registerTickerReq(26, fx, tk)
	ib.registerTickerReq(27, fx, tk)

	feedMsg(ib, "99|25|3|1795753723|1.09735|1.09738|5000000|1500000|0")
	feedMsg(ib, "99|26|4|1795753720|1.097365")
	feedMsg(ib, "99|26|2|1795753721|1.0974|20000|3|IDEALPRO|cond")
	feedMsg(ib, "12|1|27|0|0|1|1.09735|5000000")
	feedMsg(ib, "12|1|27|1|0|1|1.09734|6500000")
	feedMsg(ib, "12|1|27|0|0|0|1.09738|1500000")
	feedMsg(ib, "13|1|27|0|MM1|1|1|1.09736|1000000|1") // update bid level 0 (L2)

	d := tk.Snapshot()
	if len(d.TickByTicks) != 3 {
		t.Fatalf("tick-by-ticks = %d", len(d.TickByTicks))
	}
	ba, ok := d.TickByTicks[0].(market.TickByTickBidAsk)
	if !ok || ba.BidPrice != 1.09735 || ba.AskPrice != 1.09738 || ba.BidSize != 5e6 || ba.AskSize != 1.5e6 || ba.Time.Unix() != 1795753723 {
		t.Fatalf("bid/ask tick = %+v", d.TickByTicks[0])
	}
	if mp, ok := d.TickByTicks[1].(market.TickByTickMidPoint); !ok || mp.MidPoint != 1.097365 {
		t.Fatalf("midpoint tick = %+v", d.TickByTicks[1])
	}
	last, ok := d.TickByTicks[2].(market.TickByTickAllLast)
	if !ok || last.Price != 1.0974 || last.Size != 20000 || !last.TickAttribLast.PastLimit || !last.TickAttribLast.Unreported || last.Exchange != "IDEALPRO" || last.SpecialConditions != "cond" {
		t.Fatalf("last tick = %+v", last)
	}
	if d.Bid != 1.09735 || d.Ask != 1.09738 || d.Last != 1.0974 {
		t.Fatalf("ticker bid/ask/last = %v/%v/%v", d.Bid, d.Ask, d.Last)
	}
	if len(d.DomBids) != 2 || d.DomBids[0].Price != 1.09736 || d.DomBids[0].MarketMaker != "MM1" || d.DomBids[1].Price != 1.09734 {
		t.Fatalf("bids = %+v", d.DomBids)
	}
	if len(d.DomAsks) != 1 || d.DomAsks[0].Price != 1.09738 {
		t.Fatalf("asks = %+v", d.DomAsks)
	}
	feedMsg(ib, "12|1|27|0|2|1|0|0") // delete top bid
	if d := tk.Snapshot(); len(d.DomBids) != 1 || d.DomTicks[len(d.DomTicks)-1].Price != 1.09736 {
		t.Fatalf("after delete bids = %+v", d.DomBids)
	}
	feedMsg(ib, "12|1|27|9|2|1|0|0")  // delete beyond the book: ignored
	feedMsg(ib, "12|1|27|-1|0|1|1|1") // negative position: ignored
}

func depthTestIB(t *testing.T) (*IB, *market.Ticker) {
	t.Helper()
	ib := newTestIB()
	s := &subscription{kind: subMktDepth, con: aaplE2E()}
	ib.registerSub(5, s, 1)
	ib.depthStarted(5)
	return ib, s.ticker
}

func bidPrices(tk *market.Ticker) []float64 {
	var out []float64
	for _, l := range tk.Snapshot().DomBids {
		out = append(out, l.Price)
	}
	return out
}

// The book is emptied on the reader goroutine: when the first update of a
// (re)request arrives and when TWS resets it with error 317.
func TestDepthBookResets(t *testing.T) {
	ib, tk := depthTestIB(t)
	tk.Lock()
	tk.DomBids = []market.DOMLevel{{Price: 1}, {Price: 2}} // stale book of an earlier request
	tk.Unlock()

	feedMsg(ib, "12|1|5|0|0|1|100|10")
	feedMsg(ib, "12|1|5|1|0|1|99|10")
	if got := bidPrices(tk); !slices.Equal(got, []float64{100, 99}) {
		t.Fatalf("book after the first updates = %v, want [100 99]", got)
	}

	var ibErr *IBError
	ib.ErrorEvent.Subscribe(func(e *IBError) { ibErr = e })
	feedMsg(ib, "4|2|5|317|Market depth data has been RESET. Please empty deep book contents before applying any new entries.|")
	if got := bidPrices(tk); len(got) != 0 {
		t.Fatalf("book after error 317 = %v, want empty", got)
	}
	if ibErr == nil || !ibErr.IsWarning {
		t.Fatalf("317 should be a warning (the stream goes on): %+v", ibErr)
	}
	feedMsg(ib, "12|1|5|0|0|1|98|10")
	if got := bidPrices(tk); !slices.Equal(got, []float64{98}) {
		t.Fatalf("book after the reset = %v, want [98]", got)
	}
}

func TestPendingTickersEvent(t *testing.T) {
	ib, _ := setupTickerIB()

	var received []*market.Ticker
	ib.PendingTickersEvent.Subscribe(func(tickers []*market.Ticker) {
		received = tickers
	})

	// Simulate a tick arriving - the OnDataProcessed hook should fire PendingTickersEvent
	// We need to mark ticker as pending and call the hook manually
	ticker := ib.state.ReqID2Ticker[1]
	ib.state.MarkTickerPending(ticker)

	// Simulate packet lifecycle: DataArrived sets time, DataProcessed emits events
	ib.client.OnDataArrived()
	ib.state.MarkTickerPending(ticker) // re-mark after clear
	ib.client.OnDataProcessed()

	if len(received) != 1 {
		t.Fatalf("expected 1 pending ticker, got %d", len(received))
	}
	if received[0] != ticker {
		t.Fatal("wrong ticker in PendingTickersEvent")
	}

	// Verify time was set
	if received[0].Time.IsZero() {
		t.Fatal("ticker.Time should be set by OnDataProcessed")
	}

	// After processing, pending should be cleared
	ib.client.OnDataArrived() // simulates next packet
	if len(ib.state.PendingTickers) != 0 {
		t.Fatalf("PendingTickers should be cleared, got %d", len(ib.state.PendingTickers))
	}
}

func TestUpdateEventEmitted(t *testing.T) {
	ib := New()

	updateCount := 0
	ib.UpdateEvent.Subscribe(func(struct{}) {
		updateCount++
	})

	ib.client.OnDataProcessed()
	ib.client.OnDataProcessed()

	if updateCount != 2 {
		t.Fatalf("UpdateEvent should fire on each DataProcessed, got %d", updateCount)
	}
}

// Ensure NaN ticker fields don't cause issues in HasBidAsk
func TestTickerNaNSafety(t *testing.T) {
	tk := market.NewTicker(nil)
	if tk.HasBidAsk() {
		t.Fatal("NaN ticker should not have bid/ask")
	}
	mid := tk.Midpoint()
	if !math.IsNaN(mid) {
		t.Fatal("NaN ticker midpoint should be NaN")
	}
}
