# Testing against a live account

Tools for checking the library against a real TWS / IB Gateway without
risking orders.

## Read-only API mode

Keep "Read-Only API" enabled in TWS/Gateway while developing against a live
account. Orders, `ReqOpenOrders` and `ReqCompletedOrders` are then rejected
(the errors match `ErrReadOnlyAPI`; `SyncOrders` falls back to
`ReqAllOpenOrders`).

## ibguard: an order-blocking proxy

`cmd/ibguard` sits between the client and the gateway and blocks every order
message (place, cancel, global cancel, exercise, ...) at the socket level, as
well as `reqOpenOrders` from client id 0, which binds manual TWS orders to the
API (TWS may then cancel and resubmit them). It fails closed: only message ids
on an explicit allowlist pass, and anything else ends the session. It caps the
negotiated API version at 178, above which messages can no longer be
inspected as text.

```bash
go run ./cmd/ibguard -upstream 127.0.0.1:4001 -listen 127.0.0.1:4011 &
```

## smoketest: read-only checks

`cmd/smoketest` runs ~45 read-only checks and sanity-checks the decoded
values. Account ids are masked in the output.

```bash
go run ./cmd/smoketest -port 4011 -guard-pid $(pgrep -x ibguard)
```

`-guard-pid` enables the reconnect check (the guard drops the connection on
SIGUSR1). Pass the guard's own pid, which it logs at startup; under `go run`,
`$!` is the `go` command, which does not forward the signal.

## mdcheck: market data permissions

`cmd/mdcheck` shows which market data the account receives through the API.
It requests live data (no delayed fallback) for US stocks on each network,
OPRA options, CME/CBOT/NYMEX/COMEX/CFE futures and the SPX index, plus
tick-by-tick, 5-second bars and market depth, and prints a verdict per line
(`OK live quotes`, `OK no quotes (closed?)`, `NOT SUBSCRIBED`, `DELAYED`, ...):

```bash
go run ./cmd/mdcheck -port 4011
```

Run it during US market hours to see quotes: outside them stocks and options
have no live quotes and stock tick-by-tick / 5-second bars stay empty, without
any permission error.

## Integration tests

```bash
make test-live        # read-only integration tests (IB_PORT, default 4002)
```

### Paper trading test

Order paths are tested end to end against `internal/fakegw`, an in-process
TWS fake that speaks the v178 wire protocol (layouts follow ib_async). The
paper-account trading test (`integration_trading_test.go`) places real paper
orders and must be run by you before trading live:

```bash
IB_E2E_TRADING=1 go test -tags=integration -v -run TestIntegrationTrading .
```

### 23x5 checks (after 2026-12-06)

IBKR's 23x5 change is documented for API clients, but this client speaks
protocol v178, so some of it can only be confirmed on a paper account. Check
these by hand once the new schedule runs (the first overnight session opens
Sunday 2026-12-06, 21:00 ET), and update
[GUIDE.md](GUIDE.md#us-equity-23x5-sessions-from-2026-12-06) and the routing
check (`sessions.go`) with what you find:

1. **OVERNIGHT redirect.** `CheckSessionRouting` refuses OVERNIGHT, so send
   one paper order from a scratch build that skips the check: does IBKR
   move it to EARLY, which exchange does `openOrder` report, and is it
   rejected outside 20:00-21:00 ET?
2. **SMART + outsideRth overnight.** A small SMART LMT with `OutsideRTH`
   at about 21:30 ET: does it work in the overnight session and fill?
3. **EARLY.** A LMT on `Exchange: "EARLY"` between 20:00 and 21:00 ET, and
   the same with `OutsideRTH` from another client: what does TWS answer?
   Try EARLY on a Sunday between 20:00 and 21:00 ET too, before the
   exchanges open: `mdcheck` calls that hour weekend until IBKR says EARLY
   trades then.
4. **Trade date.** For fills at about 20:30 and 21:30 ET: the execution
   time in `execDetails`, and which day `ReqExecutions` with a time filter
   and the account's daily P&L put them on (the risk manager books them to
   the next trade date).
5. **Trading hours.** `ReqContractDetails` for AAPL: the format of
   `TradingHours` and `LiquidHours` now that sessions span calendar days.
6. **Resting orders.** A GTC `OutsideRTH` order resting across 20:00 ET:
   does it keep working into EARLY's hour or the overnight session?
