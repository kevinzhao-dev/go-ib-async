# Development

No gateway is needed for the default build and tests: the end-to-end tests
run the real client against `internal/fakegw`, a fake TWS.

## Make targets

```bash
make                  # build + vet + test (no Gateway needed)
make ci               # everything CI runs: build, lint, shuffled race tests, coverage gate
make lint             # go vet (incl. integration tag), gofmt, go mod tidy -diff
make test-race        # tests with race detector
make test-shuffle     # race detector + random test order
make cover-check      # coverage.out/.txt/.html, fails below COVERAGE_MIN (default 90%)
make fuzz-all         # every fuzz target, FUZZTIME each (default 10s)
make test-live        # integration tests (needs Gateway running)
make smoke            # read-only live smoke test (needs Gateway; see LIVE_TESTING.md)
make bench            # benchmarks
```

## Tests

| Kind | Where | What it checks |
|------|-------|----------------|
| Wire format (outbound) | `protocol/requests_test.go`, `order_wire_test.go` | Every request and `placeOrder` field-by-field against ib_async's `client.py` layout, incl. server-version branches |
| Wire format (inbound) | `ticks_test.go`, `contracts_test.go`, `historical_test.go`, `account_test.go`, `order_wire_test.go` | Every handled message decoded from the ib_async `decoder.py` layout (ticks, contract details, bars, account, portfolio, openOrder with all optional blocks, conditions) |
| Client / connection | `protocol/client_test.go`, `ib_test.go`, `reconnect_test.go`, `errors_test.go` | Handshake, version checks, disconnect/reconnect, client id fallback, heartbeat, framing limits, panic recovery, error routing |
| Market data | `market_data_test.go`, `snapshot_test.go`, `subscriptions_test.go` | Requests and cancels, one ticker per contract, snapshots, restoring subscriptions after a reconnect |
| Order lifecycle | `order/`, `internal/state/`, `orders_test.go`, `fills_test.go`, `brackets_test.go`, `sessions_test.go` | Trade status semantics, order identity, duplicates, rejects, warnings, fills and commissions, bracket legs, US equity session routing, concurrency (`-race`) |
| Risk / journal | `risk/`, `journal/`, `hooks_test.go` | Every limit, kill switch, daily loss; write-ahead, crash recovery, replay, reconcile |
| End to end | `e2e_test.go` | Real client against `internal/fakegw` (fake TWS): fills, modify/cancel, brackets, whatIf, reconnect sync, restart recovery |
| Fuzz | `protocol/fuzz_test.go` | Decoder/encoder robustness |
| Live (opt-in) | `integration*_test.go` (`//go:build integration`) | Real Gateway; `IB_E2E_TRADING=1` places paper orders |

Test files in the root package are named after the feature they cover, not
the review or release that added them: a regression test goes into the file
of the feature it guards. Shared helpers (the fakegw harness, the mock TWS and
the message feeders) live in `testutil_test.go`.

Per-package coverage is listed in [STATUS.md](../STATUS.md#test-coverage).

## CI

GitHub Actions (`.github/workflows/ci.yml`) runs on pushes and PRs to `main`:

- **test (1.24 / 1.25)**: build, `go vet` (also with `-tags=integration`), `go test -race -shuffle=on ./...`. Required for merging into `main`.
- **lint**: gofmt and `go mod tidy -diff`.
- **coverage**: `scripts/coverage.sh` with a 90% minimum; uploads `coverage.html` as an artifact and posts a per-package table to the job summary.
- **fuzz**: every fuzz target for 10s.
