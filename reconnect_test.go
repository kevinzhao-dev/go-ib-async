package ibgo

// Tests for reconnect.go: ConnectWithReconnect, client id fallbacks, the
// heartbeat, and state that must be in place before ConnectedEvent fires.

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kevinzhao-dev/go-ib-async/internal/fakegw"
)

func TestDefaultReconnectConfig(t *testing.T) {
	c := DefaultReconnectConfig()
	if c.RetryDelay <= 0 || c.ConnectTimeout <= 0 || c.ProbeInterval <= 0 || c.ProbeTimeout <= 0 || !c.SyncOrders || c.SyncTimeout <= 0 || c.MaxRetries != 0 {
		t.Fatalf("defaults = %+v", c)
	}
}

func sendMsg2(conn net.Conn, msg string) {
	payload := []byte(msg)
	header := make([]byte, 4)
	binary.BigEndian.PutUint32(header, uint32(len(payload)))
	conn.Write(header)
	conn.Write(payload)
}

func TestConnectWithReconnect(t *testing.T) {
	var connectCount int64

	// Server that accepts 2 connections, drops first quickly
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	port := l.Addr().(*net.TCPAddr).Port

	go func() {
		for i := 0; i < 2; i++ {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			// Handshake
			buf := make([]byte, 4)
			conn.Read(buf) // API\0
			conn.Read(buf) // length
			vLen := binary.BigEndian.Uint32(buf)
			vBuf := make([]byte, vLen)
			conn.Read(vBuf)
			sendMsg2(conn, "178\x00connTime\x00")

			// Read startApi
			conn.Read(buf)
			mLen := binary.BigEndian.Uint32(buf)
			mBuf := make([]byte, mLen)
			conn.Read(mBuf)

			sendMsg2(conn, "9\x001\x001\x00")
			sendMsg2(conn, "15\x001\x00DU123456\x00")

			if i == 0 {
				// First connection: drop after 100ms
				time.Sleep(100 * time.Millisecond)
				conn.Close()
			} else {
				// Second connection: stay alive
				time.Sleep(2 * time.Second)
				conn.Close()
			}
		}
	}()

	ib := New()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cfg := ReconnectConfig{
		RetryDelay: 200 * time.Millisecond,
		MaxRetries: 3,
	}

	go func() {
		ib.ConnectWithReconnect(ctx, "127.0.0.1", port, 1, cfg, func() {
			atomic.AddInt64(&connectCount, 1)
		})
	}()

	// Wait for at least one reconnection
	time.Sleep(3 * time.Second)
	cancel()

	count := atomic.LoadInt64(&connectCount)
	if count < 2 {
		t.Fatalf("expected at least 2 connections (initial + reconnect), got %d", count)
	}
}

func TestConnectWithReconnectGivesUpAfterMaxRetries(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close() // nothing listens: every attempt is refused

	ib := New()
	start := time.Now()
	err = ib.ConnectWithReconnect(ctx5s(t), "127.0.0.1", port, 1, ReconnectConfig{RetryDelay: 10 * time.Millisecond, MaxRetries: 2}, nil)
	if err == nil {
		t.Fatal("expected the last connection error")
	}
	if time.Since(start) > 3*time.Second {
		t.Fatal("retries took too long")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := ib.ConnectWithReconnect(ctx, "127.0.0.1", port, 1, DefaultReconnectConfig(), nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled context: %v", err)
	}
}

// runReconnect runs ConnectWithReconnect against the fake until the test
// ends and returns a channel that receives each successful connection.
func runReconnect(t *testing.T, ib *IB, port, clientID, fallbacks int) <-chan struct{} {
	t.Helper()
	cfg := DefaultReconnectConfig()
	cfg.RetryDelay = 20 * time.Millisecond
	cfg.ProbeInterval = 0
	cfg.SyncOrders = false
	cfg.ClientIDFallbacks = fallbacks
	ctx, cancel := context.WithCancel(context.Background())
	connected := make(chan struct{}, 16)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ib.ConnectWithReconnect(ctx, "127.0.0.1", port, clientID, cfg, func() { connected <- struct{}{} })
	}()
	t.Cleanup(func() { cancel(); <-done })
	return connected
}

func TestConnectWithReconnectFallsBackToFreeClientID(t *testing.T) {
	srv := startFake(t)
	srv.SetClientIDsInUse(7, 8)
	ib := New()
	connected := runReconnect(t, ib, srv.Port(), 7, 3)
	select {
	case <-connected:
	case <-time.After(5 * time.Second):
		t.Fatalf("never connected; last error %v", ib.LastConnectError())
	}
	if ib.ClientID() != 9 || !ib.IsConnected() || ib.LastConnectError() != nil {
		t.Fatalf("client id %d connected %v error %v", ib.ClientID(), ib.IsConnected(), ib.LastConnectError())
	}
	if got := srv.ClientIDAttempts(); !slices.Equal(got, []int64{7, 8, 9}) {
		t.Fatalf("attempts = %v, want 7, 8, 9 without waiting between them", got)
	}
}

func TestConnectWithReconnectReportsClientIDInUse(t *testing.T) {
	srv := startFake(t)
	srv.SetClientIDsInUse(7)
	ib := New()
	connected := runReconnect(t, ib, srv.Port(), 7, 0)
	waitFor(t, "a failed attempt", func() bool { return ib.LastConnectError() != nil })
	err := ib.LastConnectError()
	var herr *HandshakeError
	if !errors.Is(err, ErrClientIDInUse) || !errors.As(err, &herr) || herr.ClientID != 7 {
		t.Fatalf("err = %v", err)
	}
	if ib.IsConnected() {
		t.Fatal("IsConnected must be false while TWS refuses the client id")
	}
	if got := srv.ClientIDAttempts(); slices.Contains(got, 8) {
		t.Fatalf("attempts = %v: no fallback without ClientIDFallbacks", got)
	}

	// The other client goes away: the next attempt connects and clears it.
	srv.SetClientIDsInUse()
	select {
	case <-connected:
	case <-time.After(5 * time.Second):
		t.Fatal("never connected after the client id became free")
	}
	if ib.ClientID() != 7 || ib.LastConnectError() != nil {
		t.Fatalf("client id %d error %v", ib.ClientID(), ib.LastConnectError())
	}
}

func TestConnectWithReconnectAllFallbacksInUse(t *testing.T) {
	srv := startFake(t)
	srv.SetClientIDsInUse(7, 8)
	ib := New()
	runReconnect(t, ib, srv.Port(), 7, 1)
	waitFor(t, "a failed attempt", func() bool { return ib.LastConnectError() != nil })
	err := ib.LastConnectError()
	if !errors.Is(err, ErrClientIDInUse) || !strings.Contains(err.Error(), "client ids 7-8 are all in use") {
		t.Fatalf("err = %v", err)
	}
}

// A client that fell back keeps its id when it reconnects, so it does not
// take the configured id from the client that held it once both reconnect
// (e.g. after a TWS restart). With its id taken it moves on and wraps around.
func TestReconnectTriesLastClientIDFirst(t *testing.T) {
	srv := startFake(t)
	srv.SetClientIDsInUse(7)
	ib := New()
	connected := runReconnect(t, ib, srv.Port(), 7, 2)
	wait := func(what string) {
		t.Helper()
		select {
		case <-connected:
		case <-time.After(5 * time.Second):
			t.Fatalf("never %s; last error %v", what, ib.LastConnectError())
		}
	}
	wait("connected")
	if ib.ClientID() != 8 {
		t.Fatalf("client id %d, want 8", ib.ClientID())
	}

	// TWS restarts: client id 7 is free for an instant.
	srv.SetClientIDsInUse()
	srv.DropConnection()
	wait("reconnected")
	if got := srv.ClientIDAttempts(); ib.ClientID() != 8 || !slices.Equal(got, []int64{7, 8, 8}) {
		t.Fatalf("client id %d, attempts %v: the reconnect must try 8 first", ib.ClientID(), got)
	}

	// Its id and the next are taken: it wraps around to 7.
	srv.SetClientIDsInUse(8, 9)
	srv.DropConnection()
	wait("reconnected again")
	if got := srv.ClientIDAttempts(); ib.ClientID() != 7 || !slices.Equal(got[3:], []int64{8, 9, 7}) {
		t.Fatalf("client id %d, attempts %v: want 8, 9, 7", ib.ClientID(), got)
	}
}

// The market data type chosen before a reconnect applies to requests made
// from ConnectedEvent handlers, which run before the restore.
func TestMarketDataTypeRestoredBeforeConnectedEvent(t *testing.T) {
	srv := startFake(t)
	mdTypesSeen := make(chan int, 4)
	srv.Handle(1, func([]string) [][]byte {
		mdTypesSeen <- srv.Received(59)
		return nil
	})
	ib := New()
	var conns atomic.Int32
	ib.ConnectedEvent.Subscribe(func(struct{}) {
		if conns.Add(1) == 2 {
			if _, err := ib.ReqMktData(msftE2E(), "", false, false); err != nil {
				t.Error(err)
			}
		}
	})
	connected := startReconnecting(t, srv, ib)
	if err := ib.ReqMarketDataType(MarketDataDelayed); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "market data type", func() bool { return srv.Received(59) == 1 })
	srv.DropConnection()
	waitConnected(t, connected)
	select {
	case n := <-mdTypesSeen:
		if n != 2 {
			t.Fatalf("reqMktData arrived after %d reqMarketDataType messages, want 2 (re-applied first)", n)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no reqMktData")
	}
	if got := srv.LastRequest(59); len(got) < 3 || got[2] != "3" {
		t.Fatalf("reqMarketDataType = %v, want type 3", got)
	}
	roundTrip(t, ib)
	if n := srv.Received(59); n != 2 {
		t.Fatalf("reqMarketDataType sent %d times, want 2", n)
	}
}

// TestHeartbeatTimeoutDisconnects verifies that when the peer doesn't respond
// within ProbeTimeout, the heartbeat loop disconnects.
func TestHeartbeatTimeoutDisconnects(t *testing.T) {
	srv := newMockTWSServer(t, func(conn net.Conn) {
		// After handshake, just sit idle — don't respond to reqCurrentTime
		time.Sleep(5 * time.Second)
	})
	defer srv.close()

	ib := New()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := ib.Connect(ctx, "127.0.0.1", srv.port(), 1); err != nil {
		t.Fatalf("Connect: %v", err)
	}

	disconnected := make(chan struct{}, 1)
	ib.DisconnectedEvent.Subscribe(func(struct{}) {
		select {
		case disconnected <- struct{}{}:
		default:
		}
	})

	// Start heartbeat with very short intervals
	heartbeatDone := make(chan struct{})
	go ib.heartbeatLoop(ctx, ReconnectConfig{
		ProbeInterval: 100 * time.Millisecond,
		ProbeTimeout:  200 * time.Millisecond,
	}, ib.client.Done(), heartbeatDone)

	// Heartbeat should detect unresponsive peer and disconnect
	select {
	case <-heartbeatDone:
		// Good — heartbeat loop exited
	case <-time.After(3 * time.Second):
		t.Fatal("heartbeat loop did not exit on timeout")
	}

	// Verify disconnect happened
	select {
	case <-disconnected:
	case <-time.After(time.Second):
		t.Fatal("DisconnectedEvent not received after heartbeat timeout")
	}
}

func TestHeartbeatStopsOnContextAndDisconnect(t *testing.T) {
	srv, err := fakegw.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	ib := connectFake(t, srv)

	// Peer answers reqCurrentTime: heartbeat keeps the connection alive.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go ib.heartbeatLoop(ctx, ReconnectConfig{ProbeInterval: 20 * time.Millisecond, ProbeTimeout: 200 * time.Millisecond}, ib.client.Done(), done)
	time.Sleep(150 * time.Millisecond)
	if !ib.IsConnected() {
		t.Fatal("responsive peer must not be disconnected by the heartbeat")
	}
	if srv.Received(49) == 0 {
		t.Fatal("heartbeat sent no probe")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("heartbeat did not stop on context cancel")
	}

	// Connection loss stops the loop as well.
	done = make(chan struct{})
	go ib.heartbeatLoop(context.Background(), ReconnectConfig{ProbeInterval: time.Hour}, ib.client.Done(), done)
	srv.DropConnection()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("heartbeat did not stop on disconnect")
	}
}
