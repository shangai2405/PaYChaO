# PaYChaO: chaos testing for PayPal integrations

[![ci](https://github.com/shangai2405/PaYChaO/actions/workflows/ci.yml/badge.svg)](https://github.com/shangai2405/PaYChaO/actions/workflows/ci.yml)
![Go 1.24+](https://img.shields.io/badge/go-1.24%2B-00ADD8)
[![licence: MIT](https://img.shields.io/badge/licence-MIT-blue.svg)](LICENSE)

**`paychaos` breaks your PayPal integration on purpose, the way real networks do, and shows you where a retry would charge, refund or pay out twice.**

It is a small proxy, written in Go with no third-party dependencies, that sits between your app and the PayPal sandbox. It lets PayPal process a request and then throws the response away. Then it watches what your code does next.

![make demo: the naive client turns 20 checkouts into 24 orders and an extra refund](docs/demo.gif)

<details>
<summary><b>Contents</b></summary>

- [Why this exists](#why-this-exists)
- [How it works](#how-it-works)
- [Try it in one minute](#try-it-in-one-minute)
- [Use it with your app](#use-it-with-your-app)
- [Scenarios and faults](#scenarios-and-faults)
- [What it flags](#what-it-flags)
- [Running it in CI](#running-it-in-ci)
- [Safety](#safety)
- [Tech stack and layout](#tech-stack-and-layout)
- [Testing](#testing)
- [Limitations](#limitations)
- [In progress](#in-progress)

</details>

## Why this exists

The most expensive payment bug looks like a network blip:

```mermaid
sequenceDiagram
    participant App as Your app
    participant PC as paychaos
    participant PP as PayPal sandbox
    App->>PC: POST /v2/payments/captures/{id}/refund
    PC->>PP: forward
    PP-->>PC: 201 Created (buyer refunded)
    PC--xApp: connection reset, response lost
    Note over App: sees an error, retries without PayPal-Request-Id
    App->>PC: POST /v2/payments/captures/{id}/refund
    PC->>PP: forward
    PP-->>PC: 201 Created (buyer refunded again)
    PC-->>App: 201 Created
    Note over PC: HIGH finding, names both refund ids
```

1. Your server asks PayPal to refund a payment.
2. PayPal refunds the buyer and replies.
3. The reply never arrives (a load balancer reset, a timeout, a pod restart), or it comes back as a 500 even though the refund went through.
4. Your code sees an error and retries.

What happens next depends on one header, `PayPal-Request-Id`:

| If your retry... | PayPal... | Result |
|---|---|---|
| sends the **same** `PayPal-Request-Id` | returns the refund it already made | ✅ Safe |
| sends **no** id, or a **new** one | refunds again | ❌ Buyer refunded twice |
| doesn't happen at all | (nothing) | ⚠️ Your app records a failed refund that actually succeeded |

Local networks don't lose responses, so ordinary tests never hit this. `paychaos` makes it happen on purpose.

> PayPal's sandbox can already return a chosen error when you send a `PayPal-Mock-Response` header (a feature PayPal labels beta). That returns an error *instead of* processing the request. `paychaos` covers the other case: the request **is** processed, and the client never finds out.

## How it works

```mermaid
flowchart LR
    app["Your app or test suite"] -->|"PayPal API calls"| proxy
    subgraph engine ["paychaos engine (Go)"]
        proxy["Fault proxy"] --> auditor["Retry auditor"]
        relay["Webhook relay"]
    end
    proxy -->|"forwarded"| paypal[("PayPal sandbox or built-in mock")]
    paypal -.->|"webhooks"| relay
    relay -.->|"duplicated, delayed, reordered"| app
    auditor --> files["Terminal summary, JSON, JUnit, Markdown"]
```

1. **Break.** Every request is checked against the rules in a *scenario* file. A rule can inject a fault: reset the connection after PayPal has processed the request, answer 500, hold the response past your client's timeout, expire the access token, rate-limit. The webhook relay can duplicate, delay and reorder PayPal's webhooks.
2. **Watch.** The auditor groups attempts into operations and checks each retry: same id or a new one? Did it back off? Did it refresh the token? Did it look the order up after a `422`?
3. **Report.** Every finding names the resources involved (both refund ids, say) and the **amount it puts at risk**, per currency, never converted. You get a terminal summary and a JSON report, optionally JUnit and Markdown. It is a single Go binary with no web UI, database or server to run: everything happens in the terminal.

Every fault decision comes from a seeded random generator. The same seed and the same request order give the same faults, so a failing run can be replayed exactly.

## Try it in one minute

You need Go 1.24 or newer. No PayPal account is needed.

```bash
git clone https://github.com/shangai2405/PaYChaO.git
cd PaYChaO
make demo
```

`make demo` runs three example checkout clients through `paychaos` against the built-in mock PayPal, using [`examples/scenarios/lost-responses.json`](examples/scenarios/lost-responses.json). Each client does 20 checkouts: create an order, capture it, and partially refund every third order. With seed 7:

| Client | How it retries | What the client reports | What PayPal actually created | Findings |
|---|---|---|---|---|
| `naive-client` | No `PayPal-Request-Id`, instant retries, never refreshes its token | 13 paid, 4 refunds | **24 orders**, 19 captures, **5 refunds** | 5 high, 12 medium, 5 low (124.08 USD at risk) |
| `rotating-id-client` | A new id on every attempt | 13 paid, 4 refunds | **24 orders**, 19 captures, **5 refunds** | 5 high, 8 medium (124.08 USD at risk) |
| `safe-client` | One UUID per step, reused on retries; backoff; GET after `422` | 20 paid, 7 refunds | 20 orders, 20 captures, 7 refunds | None |

All three clients face exactly the same faults (13 lost responses, 5 rate limits, 1 expired token), so the only difference is how each one retries. The first two clients' own logs can't show you any of this. They created four extra orders and one extra refund. PayPal also holds 19 captures while they report only 13 checkouts paid: for six checkouts, a retried capture got `422 ORDER_ALREADY_CAPTURED` (seven such retries in all) and the client logged a failure instead of reading the order.

<details>
<summary><b>Findings by type</b> (from the demo reports)</summary>

| Finding | Severity | `naive-client` | `rotating-id-client` | `safe-client` |
|---|---|---|---|---|
| `UNSAFE_RETRY_AFTER_LOST_RESPONSE` (4 duplicate orders, 1 duplicate refund) | HIGH | 5 | 5 | 0 |
| `ALREADY_CAPTURED_NOT_RECONCILED` | MEDIUM | 7 | 7 | 0 |
| `MISSING_REQUEST_ID` | MEDIUM | 3 | 0 | 0 |
| `COMMITTED_BUT_REPORTED_AS_FAILED` | MEDIUM | 1 | 1 | 0 |
| `TOKEN_NOT_REFRESHED` | MEDIUM | 1 | 0 | 0 |
| `RETRY_WITHOUT_BACKOFF` | LOW | 5 | 0 | 0 |
| **Money at risk** | | **124.08 USD** | **124.08 USD** | **none** |

`rotating-id-client` does send a `PayPal-Request-Id` and waits between attempts, so it avoids the missing-id and backoff findings. It still makes every duplicate, because a new id on each retry tells PayPal it is a new request.

</details>

A finding in the terminal looks like this (resource ids change on every run):

```text
[HIGH] UNSAFE_RETRY_AFTER_LOST_RESPONSE (3.00 USD at risk)
    request #4 succeeded upstream but its response was lost; retry #5 used no PayPal-Request-Id
    on either attempt and also succeeded, so 11ESSHZNPAV9OX2RJ and B6QBRH652O7820FVY were both
    created for one operation (duplicate refund)
```

In `safe-client`'s report the same lost refund looks different: the retry carries the same `PayPal-Request-Id`, and PayPal answers with the refund it already made (the same id, `FGTY7M9LVIPV1HZ7F`, on both attempts), so nothing is flagged.

`make demo` also writes one full report per client (`paychaos-report-naive.json`, `paychaos-report-rotating-id.json`, `paychaos-report-safe.json`; a normal run writes `paychaos-report.json`). Each holds every finding with its severity, amount at risk and resource ids, every request with the fault applied to it and whether PayPal committed it, a count of the faults applied, and the total money at risk per currency.

## Use it with your app

### Against the PayPal sandbox

```bash
go install github.com/shangai2405/paychao/cmd/paychaos@latest   # or `make build`, which writes bin/paychaos

paychaos                          # built-in default scenario
paychaos -config my-scenario.json # or your own (start from `paychaos scenario > my-scenario.json`)
```

1. Point your app's PayPal API base URL at `http://127.0.0.1:8080` instead of `https://api-m.sandbox.paypal.com`.
2. Run your checkout flow or test suite as usual. Token requests to `/v1/oauth2/token` pass straight through.
3. Press Ctrl-C. The summary prints and the full report is written to `paychaos-report.json`. While it runs, a live JSON report is served at `GET /__paychaos/report`.

The process exits with status `2` if any HIGH finding was found, so it can fail a CI job. Turn that off with `-fail-on-high=false`.

### With webhooks

```bash
paychaos -webhook-listen 127.0.0.1:8081 -webhook-target http://127.0.0.1:4000/paypal/webhook
```

Here `-webhook-target` is your app's webhook endpoint. Expose the relay through a tunnel and set it as the sandbox app's webhook URL. The relay acknowledges each event to PayPal at once, then delivers it to your app with injected duplicates, random delays and shuffled order. The raw body and every `PAYPAL-*` header are forwarded unchanged, so a duplicate passes signature verification exactly like one of PayPal's own redeliveries. [`webhook-storm.json`](examples/scenarios/webhook-storm.json) turns webhook chaos up and injects no API faults.

### Command reference

| Command | What it does |
|---|---|
| `paychaos [flags]` | Run the fault proxy (and the webhook relay, if asked) until Ctrl-C |
| `paychaos [flags] -- CMD ARGS...` | Run the proxy, run `CMD` against it (`PAYCHAOS_PROXY_URL` is set for it), and stop when `CMD` exits |
| `paychaos verify-sandbox` | Measure real PayPal sandbox behaviour into a profile for `-mock-profile` |
| `paychaos mock [-listen ADDR]` | Run the PayPal-shaped mock on its own (default `127.0.0.1:12111`) |
| `paychaos scenario` | Print the default scenario as JSON |
| `paychaos validate FILE...` | Check scenario files without running anything |
| `paychaos compare BASE.json CUR.json` | Compare two reports; exit `2` on findings new in `CUR` at or above `-fail-on` (default `high`) |
| `paychaos version` | Print the version |

<details>
<summary><b>Main flags</b> (run <code>paychaos -h</code> for all of them)</summary>

| Flag | Default | Meaning |
|---|---|---|
| `-listen` | `127.0.0.1:8080` | Where the proxy listens |
| `-upstream` | `https://api-m.sandbox.paypal.com` | PayPal sandbox host, or `mock` for the built-in mock |
| `-allow-upstream` | | Extra upstream host to accept, such as a mock started with `paychaos mock` |
| `-config` | built-in scenario | Scenario JSON file |
| `-seed` | the file's seed | Override the scenario's seed |
| `-duration` | until Ctrl-C | Stop automatically after this long |
| `-report` | `paychaos-report.json` | Where to write the JSON report |
| `-junit` / `-markdown` | | Also write JUnit XML / a Markdown summary |
| `-fail-on-high` | `true` | Exit `2` if any HIGH finding exists |
| `-fail-on` | `high` | Exit `2` on any HIGH finding (`high`) or never (`none`) |
| `-mock-profile` | | With `-upstream mock`: answer like a profile measured by `verify-sandbox` |
| `-webhook-listen` / `-webhook-target` | | Turn on the webhook relay |
| `-settle-after` | `30m` | Judge and release operations idle this long, to keep memory flat on long runs |
| `-mock-exec-delay`, `-mock-server-error-every`, `-mock-request-id-ttl` | | Tune the built-in mock |

</details>

### Checking against the real sandbox: `paychaos verify-sandbox`

Some PayPal behaviour the mock copies is documented and some is a best guess. `verify-sandbox` measures it against your own sandbox app and writes a provider profile:

```bash
PAYPAL_CLIENT_ID=... PAYPAL_CLIENT_SECRET=... paychaos verify-sandbox     # writes paypal.profile.json
paychaos -upstream mock -mock-profile paypal.profile.json ...            # the mock now answers like the sandbox did
```

It talks only to the PayPal sandbox over HTTPS, reads credentials from the environment and never writes them anywhere. It creates one order, prints an approval link and waits for you to approve it as a sandbox buyer, then prints *matches*, *differs* or *failed* for each check. `paychaos verify-sandbox -upstream mock` runs the same checks against the built-in mock as a self-test.

## Running it in CI

Run your integration tests through `paychaos`, once on the base branch and once on the pull request, with the same seed and scenario. Then fail only on findings the pull request introduced:

```bash
paychaos -upstream mock -config paychaos.json -report current.json -fail-on none \
  -junit paychaos-junit.xml -markdown "$GITHUB_STEP_SUMMARY" -- make integration-test
paychaos compare -fail-on medium baseline.json current.json
```

- `-junit FILE` writes one failing test case per finding, with the amount at risk, so findings show up next to your normal test results.
- The command after `--` runs with `PAYCHAOS_PROXY_URL` pointing at the proxy, and paychaos stops when it exits. Its own exit status doesn't decide the result, since injected faults often fail tests on purpose: the findings do.
- `-markdown FILE` appends a summary table to the file, which suits `$GITHUB_STEP_SUMMARY`.
- `paychaos compare` groups findings by code, severity and path and counts them, because request numbers and resource ids differ between runs. Use the same seed, scenario and workload for both runs.

[`examples/ci/github-actions.yml`](examples/ci/github-actions.yml) is a complete GitHub Actions workflow that builds the baseline on the base branch and compares the pull request against it.

## Safety

- **Live money is refused.** Access tokens don't say whether they are sandbox or live, so the guard is a host allowlist. The engine starts only if the upstream is `api-m.sandbox.paypal.com`, `api.sandbox.paypal.com`, the built-in mock, or a host you name with `-allow-upstream`. Anything else fails at startup, before any traffic.
- **Secrets stay in the engine.** The client secret in the `/v1/oauth2/token` call is never logged, audited or written to a report. Accounts are told apart by a short hash.
- **Local by default.** The proxy, the webhook relay and the mock bind to `127.0.0.1`.

## Tech stack and layout

One Go binary (Go 1.24, standard library only, no third-party dependencies): fault proxy, retry auditor, webhook relay, PayPal-shaped mock and reports. No database, server or web UI.

```text
cmd/paychaos/       the CLI: proxy, relay, mock, scenario tools, compare, verify-sandbox
internal/chaos/     rule engine, seeded random streams, scenario loading
internal/proxy/     reverse proxy, sandbox allowlist, fault injection, connection reset
internal/audit/     operation grouping and retry-safety findings
internal/money/     amounts from PayPal request and response bodies
internal/webhook/   duplicating, delaying, reordering relay
internal/mock/      small PayPal-shaped API with PayPal-Request-Id semantics
internal/report/    JSON, terminal, JUnit and Markdown reports; report comparison
examples/           naive, rotating-id and safe clients; scenarios; CI workflows
docs/               roadmap, architecture decisions, QA report
scripts/            demo, coverage gate, GIF renderer
```

<details>
<summary><b>Design decisions</b> (the parts that are easy to get subtly wrong)</summary>

**Engine**

- **A real TCP reset, not an error.** `drop_after_commit` hijacks the client connection and closes it with `SO_LINGER` set to 0, so the client sees "connection reset by peer". A 502 would tell the client the request failed, which is a different and easier case.
- **Truncation keeps the real status.** `truncate_after_commit` writes PayPal's own status line and a `Content-Length` for the full body, then sends half of it and resets. The client holds a genuine 201; only parsing fails.
- **The PayPal call outlives the client.** For faults that cut the client off, the upstream request uses `context.WithoutCancel`, so cutting the client doesn't cancel a capture mid-flight.
- **Record before reset.** The committed attempt is recorded before the connection is reset, so the client's retry is guaranteed to see it.
- **Evidence, not guesses.** The proxy reads the created resource's id from each response, so a finding names both refund ids instead of saying a duplicate "probably" happened.
- **Reproducible.** The seeded generator draws for every matching rule whether or not it fires, and findings are sorted deterministically, so two runs with the same seed and request order print identical summaries.

More in [docs/ARCHITECTURE-DECISIONS.md](docs/ARCHITECTURE-DECISIONS.md).

</details>

## Testing

| Suite | Command | Covers |
|---|---|---|
| Engine | `make vet test cover` | Go unit and end-to-end tests with the race detector; fails below 75% coverage |
| Scenarios | `make validate` | Every bundled scenario parses and uses known faults |
| Demo | `make demo` | The three example clients end to end against the mock |

CI runs all of these, plus `staticcheck`, on every push to `main` and every pull request.

## Limitations

- The mock covers the audited operations, their GETs and idempotency, and nothing else. It isn't a PayPal emulator; use the sandbox for realistic behaviour.
- The connection reset relies on HTTP/1.1 hijacking. Over HTTP/2 the proxy falls back to an empty 502.
- Reproducing a run needs the same order of requests. Concurrent clients can reach the rule engine in a different order between runs.
- Without `operation_id`, two genuine identical purchases in a row can look like a retry if the first one hit a fault, and retries that change the body are missed.
- The proxy sees requests, not your database, so `COMMITTED_BUT_REPORTED_AS_FAILED` can't tell whether your app reconciled later through webhooks.
- An operation idle longer than `-settle-after` (default 30 minutes) is judged and released, so a retry that arrives later than that counts as a new operation.

## In progress

`paychaos verify-sandbox` has not yet been run against a real PayPal sandbox account; its checks, the profile format and the mock's use of it are tested against the built-in mock. See [docs/ROADMAP.md](docs/ROADMAP.md).

## Licence

MIT. See [LICENSE](LICENSE).

## Author

Shashaank MK ([@shangai2405](https://github.com/shangai2405))
