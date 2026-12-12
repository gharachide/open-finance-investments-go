# Open Finance Investments · Go

*English · [Português](README.pt-BR.md)*

An **open-source** fintech research project and reference implementation of a consolidated investment portfolio on top of Open Finance
Brasil: the user consents to share investments held at more than one institution, the service reads the five
investments APIs of each one (over mTLS, with certificate-bound tokens) and shows the whole portfolio, including
the risks no single bank can see.

> **Prototype.** Banks, portfolios and market data are **simulated** (Banco A, Banco B, Banco C S.A., Empresa D,
> Securitizadora E, Gestora A and B are fictional; CDI, Selic and IPCA are fixed assumptions). It is not a
> production product and is not connected to real institutions. To receive real data, a company must be a
> participant authorised by the Central Bank of Brazil and registered in the Open Finance Directory, or work with
> one. **Not investment advice.**

This repository is the Go modernization of the investments part (and the data-consent foundation) of the
Kotlin/Spring project *Open Finance Consent & Investments*. The why, the trade-offs and the numbers are in
[docs/MIGRACAO.md](docs/MIGRACAO.md) (in Portuguese); the summary is below.

## Why Go: the measurements

The goal was to run the whole demo on a free tier: **512 MB of RAM and 0.1 vCPU** for the API and the simulated
bank together. Every option was measured against that constraint, including keeping the stack.

| Option | Memory (RSS, after 200 consolidations) | 200 consolidations on 0.1 vCPU | Fits? |
|---|---|---|---|
| Kotlin/Spring, 2 JVMs, no limit | 987 MB | — | No |
| Kotlin/Spring, 2 JVMs, `MaxRAM=512m` | 674 MB | — | No |
| Kotlin/Spring as GraalVM native, `-Xmx128m` | 406 MB | 140–191 s, 4 HTTP 500s | Memory yes, CPU no |
| Go, 1 binary (API + simulated bank) | ~30 MB | 17 s, 0 errors | Yes |

On a developer machine, 200 consolidations take 3.8 s on a warmed-up JVM and 0.6 s in Go. The native build took
~9 min with peaks of 6.5 GB of RAM, and 4 reflection issues only showed up at runtime. These are demo
measurements, not a benchmark; the method is in the migration doc.

**Parity:** Kotlin and Go ran side by side and the portfolio JSON matched value for value (only list ordering
differs: Go sorts deterministically). Go reads, decrypts and keeps writing the data Kotlin wrote, in the same
database.

## In 30 seconds

```bash
make run              # or: go run ./cmd/ofci   (no Docker, no database: everything in memory)
./scripts/demo.sh     # in another terminal (needs curl and jq)
```

With Postgres: `docker compose up --build`. API at `http://localhost:8080`, contract at `/openapi.yaml`.

## What the demo shows

The investor bought CDBs from the **same issuer** (Banco C S.A.) through Banco A and through Banco B. Neither
position exceeds the R$ 250k FGC deposit-guarantee limit. Together, they do. Only consolidation shows it
(the demo script prints in Portuguese):

```
==> 3. O que só a consolidação mostra
   [HIGH] R$ 302.614,09 em Banco C S.A. somando banco-a e banco-b: R$ 52.614,09 acima do limite de R$ 250.000,00 do FGC ...
   [MEDIUM] Banco C S.A. concentra 45,9% da carteira (limite sugerido: 20,0%)
   [INFO] LCI Banco A 92% CDI vence em 2026-12-20
   [INFO] BANCC4 (Banco C PN) está 13,3% abaixo do custo de compra
==> 5. Banco B fora do ar: a carteira sai parcial e diz o que ficou de fora
   complete: false · banco-a OK · banco-b UNAVAILABLE
   alertas de FGC: 0 (o risco some quando falta um banco)
```

(values change with the date: returns are accrued up to today.)

## What is implemented

- **Data consent (Consents API v3)** as a state machine with an immutable audit trail:
  `AWAITING_AUTHORISATION → AUTHORISED → REJECTED`, with rejection, expiry of the 60-minute window, revocation by
  the user, revocation in the bank's app (detected on a 401 or by the lifecycle job) and renewal (`/extends`).
- **FAPI-BR security**: back-channel mTLS, `private_key_jwt` (PS256), PAR with a signed request object, PKCE S256,
  `iss` in the response (RFC 9207, against mix-up), single-use `state`, `id_token` validation and binding of the
  access token to our certificate (RFC 8705, `cnf.x5t#S256`), end-to-end `x-fapi-interaction-id`.
- **Encrypted tokens** with AES-256-GCM in the same format as the Kotlin `TokenCipher.kt` (`Base64(IV‖ct‖tag)`),
  read and written by both services. In production the key is mandatory; an unreadable token becomes
  "authorise again", not a 500.
- **The 5 investments APIs** (`bank-fixed-incomes`, `credit-fixed-incomes`, `treasure-titles`, `funds`,
  `variable-incomes`): paginated list, detail and balance, in parallel with at most 6 concurrent calls per
  institution; one goroutine per institution.
- **Analysis**: allocation by asset class, institution, issuer, index and liquidity; gross, net and annualised
  returns; FGC alerts (summed across institutions, covered products only), private-issuer concentration,
  maturities within 30 days and positions at a loss; simulated rebalancing by investor profile.
- **Simulated bank** with two banks and a participants Directory, the same security rules and injectable
  failures (`/mock/admin/...`), embedded in the same binary.
- **Multiple replicas**: token renewal (rotating refresh_token) is serialised across replicas with
  `pg_advisory_xact_lock`, on a dedicated connection pool.
- **Observability**: Prometheus metrics with the same `ofci_*` names as the Kotlin project, OpenTelemetry traces
  (OTLP/HTTP), JSON logs with `fapi_interaction_id` and `trace_id`, and CPF always masked. Exemplars with
  `trace_id` on the latency histograms (from a point on the chart to the trace in Tempo). Grafana dashboard and
  alert rules in [deploy/grafana](deploy/grafana), runbook in [docs/runbook.md](docs/runbook.md); full local
  stack with `docker compose --profile observability up`.

Out of scope for this migration: the accounts API and Pix Automático (they stay in the Kotlin project; the
consent and mTLS foundation is the same).

## Architecture

Hexagonal, no framework: the standard library's `net/http` and explicit wiring in `internal/bootstrap`.

```
cmd/ofci                 single binary: serve | mock | migrate | pki | version
internal/domain          pure rules (consent, investment, auth, shared), no I/O
internal/app             use cases and ports (interfaces)
internal/adapter
  ├─ httpapi             REST + Problem Details + /metrics + /openapi.yaml
  ├─ ofb                 FAPI-BR client (mTLS, JWT, PAR, tokens) and Directory
  ├─ postgres            pgx + goose (embedded migrations)
  └─ memory              in-memory repositories (dev and tests)
internal/mock            simulated transmitter (Banco A, Banco B, Directory)
internal/security        TokenCipher, keys and PS256 JWT
internal/pki             development PKI (CNPJ in otherName 2.16.76.1.3.3)
internal/observability   metrics, logs and tracing
migrations               SQL compatible with the Kotlin project's schema
```

## Configuration

Everything through environment variables (safe development defaults for running locally).
`OFCI_ENV=production` requires an encryption key, a signing key, `DATABASE_URL` and `OFCI_JOBS_TOKEN`.

| Variable | Default | Purpose |
|---|---|---|
| `PORT` / `OFCI_HTTP_ADDR` | `8080` | HTTP port |
| `OFCI_PUBLIC_URL` | `http://localhost:$PORT` | URL the browser sees (redirect and simulated bank screen) |
| `DATABASE_URL` | empty (memory) | Postgres |
| `OFCI_TOKEN_ENCRYPTION_KEY` | random | AES-256 key in Base64 |
| `OFCI_SIGNING_KEY_PATH` / `_PEM` | ephemeral | RSA key for `private_key_jwt` |
| `OFCI_MOCK` | `embedded` | `off` to use another Directory (`OFCI_DIRECTORY_URL`) |
| `OFCI_SYNC_INTERVAL` | `60s` | internal lifecycle job; `0` turns it off (use the external cron) |
| `OFCI_JOBS_TOKEN` | empty | protects `POST /internal/jobs/sync` |
| `OFCI_METRICS_USER` / `_PASSWORD` | empty | basic auth on `/metrics` |
| `OFCI_DB_GAUGES` | `false` | `ofci_consents` gauge read from the database on each scrape |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | empty | turns on trace export |
| `LOG_FORMAT` / `LOG_LEVEL` | `json` / `INFO` | logs |

Free deployment (Koyeb + Neon + Grafana Cloud + GitHub Actions): [deploy/README.md](deploy/README.md). Free tiers
sleep when idle and have quotas: fine for a demo, not a production recommendation. Because the platform
terminates TLS at its edge, the deployed demo runs the simulated bank in the same process and exercises mTLS over
loopback; `ofci mock` (docker-compose `split`) runs it as a separate service.

## Tests

```bash
make test                                         # unit + end-to-end (in memory), with -race
OFCI_TEST_DATABASE_URL=postgres://... make test   # the same end-to-end tests on Postgres
```

The end-to-end tests start the whole binary in process, with real mTLS on a local listener, and reproduce the
Kotlin project's scenarios: a two-bank portfolio with summed FGC exposure, a bank down, revocation in the bank's
app, an accounts-only consent, a token stolen with another company's certificate (401), a handshake without a
certificate, mix-up, reused `state`, isolation between users, renewal, revocation and metrics. The Postgres
integration test creates the schema with the Kotlin project's Flyway migrations, writes data in its format
(including a token encrypted by `TokenCipher.kt`) and confirms the Go service reads it and keeps writing.

Every request made by the end-to-end tests also goes through a contract validator (kin-openapi) that checks
request and response against the served `openapi.yaml`, and the suite fails if a route is undocumented or a
documented operation is never exercised. Finally, the Grafana dashboard and alerts are checked against the real
`/metrics`: a missing metric, label or value breaks the test.

## License

MIT.
