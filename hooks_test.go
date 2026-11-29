package ibgo

// Tests for hooks.go: the risk manager and journal hooks.

import (
	"testing"

	"github.com/kevinzhao-dev/go-ib-async/order"
	"github.com/kevinzhao-dev/go-ib-async/protocol"
	"github.com/kevinzhao-dev/go-ib-async/risk"
)

var _ BracketChecker = (*risk.Manager)(nil)

func TestHookGetters(t *testing.T) {
	ib := New()
	if ib.RiskManager() != nil || ib.Journal() != nil {
		t.Fatal("no hooks installed yet")
	}
	rm := risk.New(risk.Limits{}, ib)
	ib.SetRiskManager(rm)
	if ib.RiskManager() != PreTradeChecker(rm) {
		t.Fatal("RiskManager must return the installed checker")
	}
}

func TestConcurrentOrdersRespectPositionLimit(t *testing.T) {
	srv := startFake(t)
	ib := connectFake(t, srv)
	ib.SetRiskManager(risk.New(risk.Limits{MaxPositionQuantity: 1.5}, ib))
	con := aaplE2E()
	const attempts = 12
	start := make(chan struct{})
	results := make(chan error, attempts)
	for range attempts {
		go func() {
			<-start
			_, err := ib.PlaceOrder(con, order.LimitOrder("BUY", 0.5, 100))
			results <- err
		}()
	}
	close(start)
	accepted := 0
	for range attempts {
		if err := <-results; err == nil {
			accepted++
		} else if v, ok := risk.IsViolation(err); !ok || v.Rule != risk.RulePosition {
			t.Errorf("unexpected rejection: %v", err)
		}
	}
	roundTrip(t, ib)
	if n := srv.Received(protocol.MsgPlaceOrder); accepted != 3 || n != 3 || len(ib.OpenTrades()) != 3 {
		t.Fatalf("accepted %d, gateway received %d, locally open %d; want 3 each", accepted, n, len(ib.OpenTrades()))
	}
}
