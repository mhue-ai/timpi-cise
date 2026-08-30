# ntmpidesk — an NTMPI → USDC over-the-counter desk

A small website where someone sells NTMPI and the operator pays them USDC by hand.

**Status: work in progress.** The build is green and the test suite passes, but the
work was paused before it was finished — see [What is still missing](#what-is-still-missing).
Do not put this in front of customers yet.

## What it does

1. A customer picks an amount and a USDC payout address. The desk quotes a price
   and locks it for a configurable window.
2. The desk issues a deposit address and a per-order **memo** (the order code).
3. The customer sends NTMPI on the Neutaro chain from their own wallet and pastes
   the transaction hash.
4. The desk reads that transaction from a Neutaro LCD endpoint, checks the memo,
   the recipient, the denomination and the amount, and prices the payout from what
   actually arrived.
5. The operator sends the USDC themselves and records the reference.

## What it deliberately does not do

- **It holds no keys and signs nothing.** There is no hot wallet. Compromising this
  server cannot move funds — the worst an attacker gets is the order ledger.
- **It does not price against a market.** NTMPI's public markets are far too thin to
  quote from (single-digit-dollar daily DEX volume), so the operator sets the rate
  by hand and owns that decision.
- **It never auto-pays.** Confirmation and payment are separate steps, and payment is
  a human action in the operator's own wallet.

## Setup

```bash
go build -o ntmpidesk ./cmd/ntmpidesk
./ntmpidesk -init -config ntmpidesk.json     # writes a starter config
```

Then fill in `deposit_address`, `rate` and `public_url`, and set the admin token
out of band:

```bash
export NTMPIDESK_ADMIN_TOKEN="$(head -c 24 /dev/urandom | base64)"
./ntmpidesk -config ntmpidesk.json
```

The public site is at `/`, the operator console at `/admin`.

Put a TLS-terminating reverse proxy in front of it. If you do, set
`trust_proxy_headers` so rate limiting sees real client addresses — and only if the
proxy is one you control, since the header is otherwise trivial to forge.

### Chain facts this relies on

| | |
|---|---|
| Chain ID | `Neutaro-1` |
| Address prefix | `neutaro` |
| Base denom | `uneutaro` (1 NTMPI = 1e6) |
| LCD endpoints | `api2.neutaro.io`, `api3.neutaro.io` (from the Cosmos chain registry) |

Deposits are verified by **hash lookup** (`/cosmos/tx/v1beta1/txs/{hash}`), not by
event search. Hash lookup is a cheap point query every archive node answers the
same way; event search depends on the node's indexer configuration and can quietly
return nothing. Neutaro has instant finality, so there is no confirmation wait.

## Money handling

Every amount is an integer micro-unit; both NTMPI and USDC carry six decimals, so
`micro-USDC = micro-NTMPI × rate`. Rates and payouts are computed in `math/big.Rat`
and floored — a payout never rounds up. Human decimal input is parsed strictly:
`1e6`, `1/3` and `-5` are errors, not interpretations.

Anything that does not settle cleanly (wrong or missing memo, failed transaction,
late arrival, foreign token, amount outside the desk's limits) goes to **review**
for a human rather than being auto-confirmed.

## What is still missing

- Tests for `order.go`, `store.go` and the HTTP handlers. `money.go`, `addr.go` and
  `chain.go` are covered.
- No end-to-end run against a live deposit — the settlement path has only been
  exercised against a stub LCD server.
- No operator notification when an order lands (it has to be watched in the console).
- No refund flow beyond recording a note; returning NTMPI is entirely manual.
- The order ledger is a single JSON file. Fine for a handful of orders a day; back
  it up, and revisit if volume grows.

## Before running this for real

Buying crypto from strangers with USDC is a regulated activity in most
jurisdictions — in the US it generally makes the operator a money transmitter under
FinCEN rules, with registration and AML obligations. That is a question for a
lawyer in the relevant jurisdiction, not something this code answers.
