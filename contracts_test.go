package ibgo

// Tests for contract lookups: contract details, QualifyContracts, matching
// symbols, market rules, head timestamps and option chain parameters.

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kevinzhao-dev/go-ib-async/contract"
	"github.com/kevinzhao-dev/go-ib-async/internal/fakegw"
)

func contractDetailsMsg(reqID, secType, lastTimes string) []byte {
	return fakegw.Msg(10, reqID, "AAPL", secType, lastTimes, 0.0, "", "SMART", "USD", "AAPL", "NMS", "NMS", 265598, 0.01,
		"", "ACTIVETIM,LMT,MKT", "SMART,NASDAQ", 1, 0, `APPLE INC`, "NASDAQ", "202312", "Technology", "Computers", "Computers",
		"US/Eastern", "20231019:0930-20231019:1600", "20231019:0930-20231019:1600", "", 0,
		1, "ISIN", "US0378331005",
		1, "", "", "26,26", "", "COMMON", 0.0001, 0.0001, 100)
}

func TestReqContractDetails(t *testing.T) {
	srv := startFake(t)
	srv.Handle(9, func(req []string) [][]byte {
		id := req[2]
		return [][]byte{
			contractDetailsMsg(id, "STK", ""),
			contractDetailsMsg(id, "OPT", "20240119 16:00 America/New_York"),
			contractDetailsMsg(id, "FUT", "20240315-09:30-US/Central"),
			fakegw.Msg(52, 1, id),
		}
	})
	ib := connectFake(t, srv)

	details, err := ib.ReqContractDetails(ctx5s(t), contract.Stock("AAPL", "SMART", "USD"))
	if err != nil {
		t.Fatal(err)
	}
	if len(details) != 3 {
		t.Fatalf("details = %d, want 3", len(details))
	}
	d := details[0]
	c := d.Contract
	if c.ConID != 265598 || c.Symbol != "AAPL" || c.PrimaryExchange != "NASDAQ" || c.TradingClass != "NMS" || c.LocalSymbol != "AAPL" {
		t.Fatalf("contract = %+v", c)
	}
	if d.MinTick != 0.01 || d.LongName != "APPLE INC" || d.MarketName != "NMS" || d.OrderTypes != "ACTIVETIM,LMT,MKT" ||
		d.Industry != "Technology" || d.MarketRuleIDs != "26,26" || d.StockType != "COMMON" || d.SuggestedSizeIncrement != 100 ||
		d.MinSize != 0.0001 || d.PriceMagnifier != 1 || d.ContractMonth != "202312" {
		t.Fatalf("details = %+v", d)
	}
	if len(d.SecIDList) != 1 || d.SecIDList[0].Tag != "ISIN" || d.SecIDList[0].Value != "US0378331005" {
		t.Fatalf("secIdList = %+v", d.SecIDList)
	}
	if o := details[1]; o.Contract.LastTradeDateOrContractMonth != "20240119" || o.LastTradeTime != "16:00" || o.TimeZoneID != "America/New_York" {
		t.Fatalf("space-separated lastTimes: %q %q %q", o.Contract.LastTradeDateOrContractMonth, o.LastTradeTime, o.TimeZoneID)
	}
	if f := details[2]; f.Contract.LastTradeDateOrContractMonth != "20240315" || f.LastTradeTime != "09:30" || f.TimeZoneID != "US/Central" {
		t.Fatalf("dash-separated lastTimes: %q %q %q", f.Contract.LastTradeDateOrContractMonth, f.LastTradeTime, f.TimeZoneID)
	}
	if req := srv.LastRequest(9); len(req) < 3 || req[4] != "AAPL" {
		t.Fatalf("request = %q", req)
	}
}

func TestReqContractDetailsError(t *testing.T) {
	srv := startFake(t)
	srv.Handle(9, func(req []string) [][]byte {
		return [][]byte{fakegw.Msg(4, 2, req[2], 200, "No security definition has been found for the request", "")}
	})
	ib := connectFake(t, srv)
	var evt atomic.Pointer[IBError]
	ib.ErrorEvent.Subscribe(func(e *IBError) { evt.Store(e) })

	con := contract.Stock("NOPE", "SMART", "USD")
	_, err := ib.ReqContractDetails(ctx5s(t), con)
	var re *RequestError
	if !errors.As(err, &re) || re.Code != 200 || !strings.Contains(re.Error(), "200") {
		t.Fatalf("err = %v, want RequestError 200", err)
	}
	if e := evt.Load(); e == nil || e.Contract != con || !strings.Contains(e.Error(), "No security definition") {
		t.Fatalf("error event = %+v", e)
	}
}

func TestQualifyContracts(t *testing.T) {
	srv := startFake(t)
	srv.Handle(9, func(req []string) [][]byte {
		id := req[2]
		switch req[4] {
		case "AAPL":
			return [][]byte{contractDetailsMsg(id, "STK", ""), fakegw.Msg(52, 1, id)}
		case "DUP":
			return [][]byte{contractDetailsMsg(id, "STK", ""), contractDetailsMsg(id, "STK", ""), fakegw.Msg(52, 1, id)}
		default:
			return [][]byte{fakegw.Msg(4, 2, id, 200, "No security definition has been found for the request", "")}
		}
	})
	ib := connectFake(t, srv)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	good := contract.Stock("AAPL", "SMART", "USD")
	dup := contract.Stock("DUP", "SMART", "USD")
	missing := contract.Stock("NOPE", "SMART", "USD")
	err := ib.QualifyContracts(ctx, good, dup, missing)
	if good.ConID == 0 || good.Exchange != "SMART" {
		t.Fatalf("not qualified: %+v", good)
	}
	if dup.ConID != 0 || missing.ConID != 0 {
		t.Fatal("failed contracts must stay untouched")
	}
	var qe *QualifyError
	if !errors.Is(err, ErrAmbiguousContract) || !errors.Is(err, ErrContractNotFound) || !errors.As(err, &qe) {
		t.Fatalf("err = %v", err)
	}
	if err := ib.QualifyContracts(ctx, contract.Stock("AAPL", "SMART", "USD")); err != nil {
		t.Fatalf("single qualify: %v", err)
	}
}

// QualifyContracts may get the same pointer twice (no data race: run with
// -race) and keeps IncludeExpired, a request option.
func TestQualifyContractsAliasedAndIncludeExpired(t *testing.T) {
	srv := startFake(t)
	srv.Handle(9, func(req []string) [][]byte {
		return [][]byte{contractDetailsMsg(req[2], "STK", ""), fakegw.Msg(52, 1, req[2])}
	})
	ib := connectFake(t, srv)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c := contract.Stock("AAPL", "SMART", "USD")
	c.IncludeExpired = true
	if err := ib.QualifyContracts(ctx, c, c); err != nil {
		t.Fatal(err)
	}
	if c.ConID != 265598 || c.Exchange != "SMART" || !c.IncludeExpired {
		t.Fatalf("qualified contract = %+v", c)
	}
}

func TestContractLookupHandlers(t *testing.T) {
	srv := startFake(t)
	srv.Handle(81, func(req []string) [][]byte {
		return [][]byte{fakegw.Msg(79, req[1], 2,
			6223250, "TSM", "STK", "NYSE", "USD", 5, "CFD", "OPT", "IOPT", "WAR", "BAG", "TAIWAN SEMICONDUCTOR-SP ADR", "",
			589552755, "TSME", "STK", "ARCA", "USD", 0, "THRIVENT SML-MDC EQ ETF-US I", "")}
	})
	srv.Handle(91, func(req []string) [][]byte { return [][]byte{fakegw.Msg(93, req[1], 1, 0, 0.01)} })
	srv.Handle(87, func(req []string) [][]byte { return [][]byte{fakegw.Msg(88, req[1], "19801212-14:30:00")} })
	srv.Handle(49, func([]string) [][]byte { return [][]byte{fakegw.Msg(49, 1, 1795753114)} })
	ib := connectFake(t, srv)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	syms, err := ib.ReqMatchingSymbols(ctx, "TSM")
	if err != nil || len(syms) != 2 || syms[0].Contract.ConID != 6223250 || syms[0].Contract.PrimaryExchange != "NYSE" ||
		len(syms[0].DerivativeSecTypes) != 5 || syms[0].Contract.Description != "TAIWAN SEMICONDUCTOR-SP ADR" || syms[1].Contract.Symbol != "TSME" {
		t.Fatalf("symbols = %+v err=%v", syms, err)
	}
	incs, err := ib.ReqMarketRule(ctx, 4563)
	if err != nil || len(incs) != 1 || incs[0].Increment != 0.01 {
		t.Fatalf("market rule = %+v err=%v", incs, err)
	}
	head, err := ib.ReqHeadTimeStamp(ctx, aaplE2E(), "TRADES", true)
	if err != nil || !head.Equal(time.Date(1980, 12, 12, 14, 30, 0, 0, time.UTC)) {
		t.Fatalf("head = %v err=%v", head, err)
	}
	waitFor(t, "cancelHeadTimeStamp", func() bool { return srv.Received(90) == 1 })
	now, err := ib.ReqCurrentTime(ctx)
	if err != nil || now.Unix() != 1795753114 {
		t.Fatalf("current time = %v err=%v", now, err)
	}
}

func TestReqSecDefOptParams(t *testing.T) {
	srv := startFake(t)
	srv.Handle(78, func(req []string) [][]byte {
		id := req[1]
		return [][]byte{
			fakegw.Msg(75, id, "SMART", 265598, "AAPL", "100", 2, "20231020", "20231027", 3, 170.0, 175.0, 180.0),
			fakegw.Msg(75, id, "CBOE", 265598, "AAPL", "100", 1, "20231020", 1, 175.0),
			fakegw.Msg(76, id),
		}
	})
	ib := connectFake(t, srv)
	chains, err := ib.ReqSecDefOptParams(ctx5s(t), "AAPL", "", "STK", 265598)
	if err != nil {
		t.Fatal(err)
	}
	if len(chains) != 2 {
		t.Fatalf("chains = %d", len(chains))
	}
	c := chains[0]
	if c.Exchange != "SMART" || c.UnderlyingConID != 265598 || c.TradingClass != "AAPL" || c.Multiplier != "100" ||
		!reflect.DeepEqual(c.Expirations, []string{"20231020", "20231027"}) || !reflect.DeepEqual(c.Strikes, []float64{170, 175, 180}) {
		t.Fatalf("chain = %+v", c)
	}
}
