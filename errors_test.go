package ibgo

// Tests for TWS error handling: error types, warnings versus rejections,
// validation errors (321), read-only API mode, and errors that carry the
// failed request's contract.

import (
	"context"
	"errors"
	"math"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kevinzhao-dev/go-ib-async/contract"
	"github.com/kevinzhao-dev/go-ib-async/internal/fakegw"
	"github.com/kevinzhao-dev/go-ib-async/internal/state"
	"github.com/kevinzhao-dev/go-ib-async/order"
)

func TestErrorTypes(t *testing.T) {
	e := &IBError{ReqID: 4, Code: 201, Message: "rejected"}
	if !strings.Contains(e.Error(), "201") || !strings.Contains(e.Error(), "rejected") {
		t.Fatal(e.Error())
	}
	re := &RequestError{ReqID: 4, Code: 162, Message: "pacing"}
	if !strings.Contains(re.Error(), "162") || !strings.Contains(re.Error(), "pacing") {
		t.Fatal(re.Error())
	}
	for _, sentinel := range []error{ErrNotConnected, ErrDisconnected, ErrTimeout, ErrRequestCancelled, ErrOrderDone, ErrUseWhatIfOrder} {
		if sentinel.Error() == "" {
			t.Fatal("sentinel without message")
		}
	}
	if UnsetDouble != math.MaxFloat64 || UnsetInteger != math.MaxInt32 {
		t.Fatal("sentinels changed")
	}
}

func TestIBErrorEvent(t *testing.T) {
	srv := newMockTWSServer(t, func(conn net.Conn) {
		// Send an error message (msgId=4)
		sendMsg(conn, "4\x002\x0042\x00321\x00Invalid contract\x00\x00")
		time.Sleep(100 * time.Millisecond)
	})
	defer srv.close()

	ib := New()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	errCh := make(chan *IBError, 1)
	ib.ErrorEvent.Subscribe(func(e *IBError) {
		errCh <- e
	})

	err := ib.Connect(ctx, "127.0.0.1", srv.port(), 1)
	if err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	defer ib.Disconnect()

	select {
	case ibErr := <-errCh:
		if ibErr.Code != 321 {
			t.Fatalf("error code = %d, want 321", ibErr.Code)
		}
		if ibErr.ReqID != 42 {
			t.Fatalf("reqID = %d, want 42", ibErr.ReqID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ErrorEvent not received")
	}
}

func TestRequestErrorIsIBError(t *testing.T) {
	srv := startFake(t)
	srv.Handle(9, func(req []string) [][]byte {
		return [][]byte{fakegw.Msg(4, 2, req[2], 200, "No security definition has been found for the request", "")}
	})
	ib := connectFake(t, srv)
	var evt *IBError
	ib.ErrorEvent.Subscribe(func(e *IBError) { evt = e })
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err := ib.ReqContractDetails(ctx, contract.Stock("ZZZZ", "SMART", "USD"))
	var ibe *IBError
	if !errors.As(err, &ibe) || ibe.Code != 200 {
		t.Fatalf("err = %v, want *IBError 200", err)
	}
	var re *RequestError
	if !errors.As(err, &re) {
		t.Fatal("RequestError alias no longer matches")
	}
	if ibe.Contract == nil || ibe.Contract.Symbol != "ZZZZ" {
		t.Fatalf("error contract = %+v", ibe.Contract)
	}
	if evt != ibe {
		t.Fatal("ErrorEvent and returned error should be the same value")
	}
}

func TestErrorWarningKeepsOrderLive(t *testing.T) {
	ib := New()
	ib.client.SetServerVersion(178)
	ib.client.ClientID = 1
	tr := liveTrade(ib, 5, order.StatusSubmitted)

	var events atomic.Int32
	tr.StatusEvent.Subscribe(func(*order.Trade) { events.Add(1) })
	feed(ib, ib.handleError, "4", "2", "5", "399", "Order Message: Warning: your order will not be placed at the exchange until ...", "")

	if tr.Status() != order.StatusValidationError || !tr.IsActive() || tr.IsDone() {
		t.Fatalf("warning must keep the order active, status %s", tr.Status())
	}
	if events.Load() != 1 {
		t.Fatalf("status events = %d", events.Load())
	}
}

func TestErrorRejectCancelsOrder(t *testing.T) {
	ib := New()
	ib.client.SetServerVersion(178)
	ib.client.ClientID = 1
	tr := liveTrade(ib, 6, order.StatusPendingSubmit)
	cancelled := tr.CancelledEvent.Once()

	feed(ib, ib.handleError, "4", "2", "6", "201", "Order rejected - reason: no margin", `{"reason":"margin"}`)
	select {
	case <-cancelled:
	default:
		t.Fatal("CancelledEvent not fired")
	}
	if tr.Status() != order.StatusCancelled || tr.AdvancedError == "" {
		t.Fatalf("status %s advanced %q", tr.Status(), tr.AdvancedError)
	}

	// 110 (price increment) is a warning, except for a not-yet-acked order.
	tr2 := liveTrade(ib, 7, order.StatusPendingSubmit)
	feed(ib, ib.handleError, "4", "2", "7", "110", "The price does not conform to the minimum price variation", "")
	if tr2.Status() != order.StatusCancelled {
		t.Fatalf("110 on PendingSubmit order: status %s", tr2.Status())
	}
}

func TestErrorWarningDoesNotFailRequest(t *testing.T) {
	ib := New()
	ib.client.SetServerVersion(178)
	ch := ib.state.StartReq(42, nil)

	var got atomic.Pointer[IBError]
	ib.ErrorEvent.Subscribe(func(e *IBError) { got.Store(e) })

	// Info code: logged only.
	feed(ib, ib.handleError, "4", "2", "-1", "2104", "Market data farm connection is OK:usfarm", "")
	if got.Load() != nil {
		t.Fatal("info codes must not reach ErrorEvent")
	}
	// Delayed-data notice (10167) is a warning: the request stays pending.
	feed(ib, ib.handleError, "4", "2", "42", "10167", "Requested market data is not subscribed. Displaying delayed market data.", "")
	if e := got.Load(); e == nil || !e.IsWarning {
		t.Fatalf("warning event = %+v", e)
	}
	if !ib.state.Requests.Has(42) {
		t.Fatal("warning must not end the request")
	}
	// A real error ends it with a RequestError.
	feed(ib, ib.handleError, "4", "2", "42", "200", "No security definition has been found", "")
	res := <-ch
	var re *RequestError
	if !errors.As(res.Err, &re) || re.Code != 200 {
		t.Fatalf("request result err = %v", res.Err)
	}
}

func TestValidationError321FailsPendingRequest(t *testing.T) {
	srv := startFake(t)
	srv.Handle(20, func(req []string) [][]byte {
		return [][]byte{fakegw.Msg(4, 2, req[1], 321, "Error validating request.-'bH' : cause - Historical data bar size setting is invalid.", "")}
	})
	ib := connectFake(t, srv)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	start := time.Now()
	_, err := ib.ReqHistoricalData(ctx, aaplE2E(), "", "1 D", "7 mins", "TRADES", true, 1)
	var ibe *IBError
	if !errors.As(err, &ibe) || ibe.Code != 321 || ibe.IsWarning {
		t.Fatalf("err = %v, want non-warning IBError 321", err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("request was not failed immediately")
	}
}

func TestPendingSubmitOrderRejectedBy321(t *testing.T) {
	ib := newTestIB()
	tr := order.NewTrade(aaplE2E(), order.LimitOrder("BUY", 1, 10))
	tr.Order.OrderID = 55
	tr.Order.ClientID = ib.ClientID()
	tr.OrderStatus.Status = order.StatusPendingSubmit
	ib.state.Trades[state.OrderKey{ClientID: ib.ClientID(), OrderID: 55}] = tr
	dispatch(ib, "4", "2", "55", "321", readOnlyMsg, "")
	if tr.Status() != order.StatusCancelled {
		t.Fatalf("status = %s, want Cancelled", tr.Status())
	}
}

func TestReadOnlyRejectionsFailFast(t *testing.T) {
	srv := startFake(t)
	srv.Handle(5, readOnlyReply("cp"))
	srv.Handle(99, readOnlyReply("bZ"))
	ib := connectFake(t, srv)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := ib.ReqOpenOrders(ctx); !errors.Is(err, ErrReadOnlyAPI) {
		t.Fatalf("ReqOpenOrders err = %v, want ErrReadOnlyAPI", err)
	}
	if _, err := ib.ReqCompletedOrders(ctx, false); !errors.Is(err, ErrReadOnlyAPI) {
		t.Fatalf("ReqCompletedOrders err = %v, want ErrReadOnlyAPI", err)
	}
	// reqAllOpenOrders works in read-only mode and must not be failed by a
	// stray read-only error for another request.
	if _, err := ib.ReqAllOpenOrders(ctx); err != nil {
		t.Fatalf("ReqAllOpenOrders: %v", err)
	}
	if ctx.Err() != nil {
		t.Fatal("requests waited for the timeout")
	}
}

func TestReadOnlyErrorDoesNotFailUnrelatedSingles(t *testing.T) {
	ib := newTestIB()
	key := int64(-42)
	ch := ib.state.StartReq(key, nil)
	ib.openOrdersReq.key.Store(key) // reqAllOpenOrders in flight (not rejectable)
	dispatch(ib, "4", "2", "-1", "321", readOnlyMsg, "")
	select {
	case <-ch:
		t.Fatal("reqAllOpenOrders must not be failed by a read-only error")
	default:
	}
	ib.openOrdersReq.roRejected.Store(true)
	dispatch(ib, "4", "2", "-1", "321", readOnlyMsg, "")
	res := <-ch
	if !errors.Is(res.Err, ErrReadOnlyAPI) {
		t.Fatalf("err = %v", res.Err)
	}
}

// Errors of bar subscriptions carry the request's contract pointer, so a
// caller can tell which request failed (cmd/mdcheck relies on it).
func TestSubscriptionErrorsCarryContract(t *testing.T) {
	srv := startFake(t)
	srv.Handle(50, func(req []string) [][]byte {
		return [][]byte{fakegw.Msg(4, 2, req[2], 354, "Requested market data is not subscribed.", "")}
	})
	ib := connectFake(t, srv)
	errs := make(chan *IBError, 1)
	ib.ErrorEvent.Subscribe(func(e *IBError) {
		if e.Code == 354 {
			errs <- e
		}
	})
	con := aaplE2E()
	if _, err := ib.ReqRealTimeBars(con, 5, "TRADES", false); err != nil {
		t.Fatal(err)
	}
	select {
	case e := <-errs:
		if e.Contract != con {
			t.Fatalf("error contract = %v, want the request's pointer", e.Contract)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no error")
	}
}
