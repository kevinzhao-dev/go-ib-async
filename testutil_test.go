package ibgo

// Shared helpers for the tests of this package: the internal/fakegw harness
// (startFake, connectFake, startReconnecting), a scripted mock TWS
// (mockTWSServer), and feeders that push inbound messages through the real
// dispatcher (dispatch, feedMsg, feed). Message layouts follow ib_async's
// decoder at server version 178; many are copied from live IB Gateway
// traffic.

import (
	"context"
	"encoding/binary"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kevinzhao-dev/go-ib-async/contract"
	"github.com/kevinzhao-dev/go-ib-async/internal/fakegw"
	"github.com/kevinzhao-dev/go-ib-async/internal/state"
	"github.com/kevinzhao-dev/go-ib-async/order"
	"github.com/kevinzhao-dev/go-ib-async/protocol"
)

const e2eClientID = 7

func startFake(t *testing.T) *fakegw.Server {
	t.Helper()
	srv, err := fakegw.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	return srv
}

func connectFake(t *testing.T, srv *fakegw.Server) *IB {
	t.Helper()
	ib := New()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := ib.Connect(ctx, "127.0.0.1", srv.Port(), e2eClientID); err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(ib.Disconnect)
	return ib
}

// startReconnecting runs ConnectWithReconnect against srv; every
// (re)connection sends on the returned channel. It returns after the first
// connection.
func startReconnecting(t *testing.T, srv *fakegw.Server, ib *IB) <-chan struct{} {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cfg := DefaultReconnectConfig()
	cfg.RetryDelay = 20 * time.Millisecond
	cfg.ProbeInterval = 0
	cfg.SyncOrders = false
	connected := make(chan struct{}, 8)
	done := make(chan struct{})
	go func() {
		_ = ib.ConnectWithReconnect(ctx, "127.0.0.1", srv.Port(), e2eClientID, cfg, func() { connected <- struct{}{} })
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("ConnectWithReconnect did not stop")
		}
	})
	waitConnected(t, connected)
	return connected
}

func waitConnected(t *testing.T, connected <-chan struct{}) {
	t.Helper()
	select {
	case <-connected:
	case <-time.After(5 * time.Second):
		t.Fatal("not (re)connected")
	}
}

// roundTrip makes the reader process everything the fake sent before.
func roundTrip(t *testing.T, ib *IB) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := ib.ReqCurrentTime(ctx); err != nil {
		t.Fatal(err)
	}
}

func aaplE2E() *contract.Contract {
	c := contract.Stock("AAPL", "SMART", "USD")
	c.ConID = 265598
	c.LocalSymbol = "AAPL"
	c.TradingClass = "NMS"
	return c
}

func msftE2E() *contract.Contract {
	c := contract.Stock("MSFT", "SMART", "USD")
	c.ConID = 272093
	return c
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func waitStatus(t *testing.T, tr *order.Trade, status string) {
	t.Helper()
	waitFor(t, "status "+status+" (have "+tr.Status()+")", func() bool { return tr.Status() == status })
}

func ctx5s(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// mockTWSServer simulates a TWS/Gateway for integration-style testing.
type mockTWSServer struct {
	listener net.Listener
	t        *testing.T
	// onConnected is called after handshake, allowing custom message sequences
	onConnected func(conn net.Conn)
}

func (s *mockTWSServer) port() int {
	return s.listener.Addr().(*net.TCPAddr).Port
}

func (s *mockTWSServer) close() {
	s.listener.Close()
}

func (s *mockTWSServer) serve() {
	conn, err := s.listener.Accept()
	if err != nil {
		return
	}
	defer conn.Close()

	// Read handshake
	buf := make([]byte, 4)
	conn.Read(buf) // "API\0"
	conn.Read(buf) // length prefix
	vLen := binary.BigEndian.Uint32(buf)
	vBuf := make([]byte, vLen)
	conn.Read(vBuf)

	// Send server version
	sendMsg(conn, "178\x00connTime\x00")

	// Read startApi
	hdr := make([]byte, 4)
	conn.Read(hdr)
	msgLen := binary.BigEndian.Uint32(hdr)
	msgBuf := make([]byte, msgLen)
	conn.Read(msgBuf)

	// Send nextValidId + managedAccounts
	sendMsg(conn, "9\x001\x001\x00")
	sendMsg(conn, "15\x001\x00DU123456\x00")

	if s.onConnected != nil {
		s.onConnected(conn)
	}

	// Keep alive
	time.Sleep(500 * time.Millisecond)
}

func newMockTWSServer(t *testing.T, onConnected func(conn net.Conn)) *mockTWSServer {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &mockTWSServer{listener: l, t: t, onConnected: onConnected}
	go s.serve()
	return s
}

func sendMsg(conn net.Conn, msg string) {
	payload := []byte(msg)
	header := make([]byte, 4)
	binary.BigEndian.PutUint32(header, uint32(len(payload)))
	conn.Write(header)
	conn.Write(payload)
}

// dispatch feeds one message through the real dispatcher (msgId first).
func dispatch(ib *IB, fields ...string) {
	r := protocol.NewFieldReader(fields)
	r.Skip(1)
	id, _ := strconv.Atoi(fields[0])
	ib.handleMessage(id, r)
}

func newTestIB() *IB {
	ib := New()
	ib.client.SetServerVersion(178)
	return ib
}

func split(msg string) []string { return strings.Split(msg, "|") }

func feedMsg(ib *IB, msg string) { dispatch(ib, split(msg)...) }

func feed(ib *IB, handler func(*protocol.FieldReader), fields ...string) {
	r := protocol.NewFieldReader(fields)
	r.Skip(1) // msgId
	handler(r)
}

func liveTrade(ib *IB, orderID int64, status string) *order.Trade {
	o := order.LimitOrder("BUY", 10, 100)
	o.OrderID = orderID
	o.ClientID = ib.ClientID()
	tr := &order.Trade{Contract: contract.Stock("AAPL", "SMART", "USD"), Order: o,
		OrderStatus: &order.OrderStatus{OrderID: orderID, Status: status}}
	ib.state.Trades[state.OrderKey{ClientID: o.ClientID, OrderID: orderID}] = tr
	return tr
}

const readOnlyMsg = "Error validating request.-'cp' : cause - The API interface is currently in Read-Only mode."

func readOnlyReply(code string) func([]string) [][]byte {
	return func([]string) [][]byte {
		return [][]byte{fakegw.Msg(4, 2, -1, 321, "Error validating request.-'"+code+"' : cause - The API interface is currently in Read-Only mode.", "")}
	}
}

func itoa(n int64) string {
	return protocol.EncodeField(int(n))
}

func ftoa(f float64) string {
	return protocol.EncodeField(f)
}
