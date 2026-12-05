# Development

Local setup, the benchmark, and tool behaviour checked by hand.

## Local setup

- `make up` starts, on loopback and for dev only: Postgres 18 on `54329` (superuser `postgres`/`postgres`; role passwords equal role names), Dex on `5556`, Redpanda v25.3.1 on `19092` (no auth), Redpanda Console on `http://localhost:8085` (event topics decoded as `cbs.events.v1.Event`), pgweb on `http://localhost:8086` (every database as `cbs_viewer`, which bypasses row-level security and writes nothing).
- `compose/initdb` creates roles and databases once per volume; after a change there or anywhere in the stack: `make down && make up`.
- Dex users, password `password`: `maker@`, `checker@`, `outsider@` (no role), `demo@` and `demo-checker@` (the staff of `make smoke`), all `@example.com`. Machine clients `channel-a`, `channel-b`. After a Dex config change: `docker compose restart dex`.
- `make run` starts Ledger, Core with `-hook-url`, the relay, the console (`http://127.0.0.1:8082`), Core's listener for services, `gateway simrail` on `127.0.0.1:8084`, `gateway hooks` on `127.0.0.1:8088` (screening denies `devstack.ScreeningDeny`; the fraud scorer decides on `SIMRAIL_DEBIT`, which `make run` gives a fail-open hook policy: a payment out of at least 80% of what three names paid in since the account's last debit is refused with `screening_vetoed`, the console's hook decisions show the reason `pass_through`, and `SELECT * FROM fraud_decisions` in `cbs_gateway` shows every score), `gateway webhooks` (parks after 35 s of failures) with the tenant's endpoint at the sandbox's receiver on `127.0.0.1:8090`, and the sandbox page on `http://127.0.0.1:8089`, which also starts the customers' traffic (13 accounts opened at the start, a seed, seconds per simulated day); a synthetic round adds an endpoint at `127.0.0.1:8087` for itself and disables it after, with a new tenant per run; it prints whom to sign in as. Not started: `gateway edge`. On stop it drops its slots and topics; a killed run leaves them. Dex keeps its own session: signing out of the console and in again is the same user until Dex's session ends, so a second user needs another browser profile.
- `make stack` runs Ledger, Core, relay, webhook sender and the synthetic check as containers on the databases `cbs_stack_*`, next to `make run` and the tests. `docker compose logs synthetic` shows a round a minute; `make stack-check` waits for a pass. `stack-init` keeps certificates, keys and the tenant in the volume `cbs_stack`, which `make down` removes and plain `docker compose down` does not (a kept volume names a tenant the new Postgres lacks).
- Leftovers of killed runs: `docker compose exec redpanda rpk topic delete -r 'cbs\..*'` (Redpanda refuses new topics past about 200 partitions), and `SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE NOT active`.
- Each binary without arguments prints its configuration. `*_OWNER_DSN` and `*_APP_DSN` override the connection strings of `make run` and `make smoke`; `CBS_TEST_ADMIN_DSN` points the tests at another server.
- The Gateway by hand: `gateway maintain` migrates; `gateway webhooks -wrapping-key-file <file with 32 bytes in hex> -allow-private-endpoints` (the edge and `admin add-endpoint` take the same file as `GATEWAY_WRAPPING_KEY_FILE`); `gateway edge -oidc-issuer http://127.0.0.1:5556/dex -allow-private-endpoints` on `127.0.0.1:8083`; `gateway simrail` needs Core's listener for services and the `-core-tls` files of a certificate on Core's `-service-allow`. A machine token: `curl -s -u channel-a:channel-a-dev-secret -d grant_type=client_credentials http://127.0.0.1:5556/dex/token`; subject `CgljaGFubmVsLWE` (`channel-b`: `CgljaGFubmVsLWI`); `gateway admin add-credential <tenant> <subject> webhooks:read,webhooks:write` gives it a tenant.
- Test databases: `ledgertest.New(t)`, `coretest.New(t)`, `gatewaytest.New(t)`, with a test clock at 2026-01-15 and partitions from January 2026 to January 2027; a clock outside fails every posting and event. The webhook tests take about 30 s.
- Revisit the Stop hook after 2027-01-15 (added 2026-12-04). `.claude/hooks/stop.log` has a line per run (`rc`, seconds). Ask: how often it failed and whether Claude's repair was right; whether the seconds hurt; whether `go fix` or `--fix` rewrote something wrongly; whether Claude still runs `make gen`/`lint` by hand. Candidates then: `forbidigo` for the clock and id rules, `errorlint`, `exhaustive`, `nilerr`, `contextcheck`, `gosec`; a hook that tests changed packages. Delete this entry when done.

## B1 results

2026-12-03, Apple M2, Postgres 18 in Docker Desktop with defaults, `make bench` (3 s per case, no race detector). One run; not a capacity figure.

| Case | Transactions per second | Per transaction |
| --- | --- | --- |
| one writer | 331 | 3.0 ms |
| 16 writers, own accounts, one calendar | 1102 | 0.91 ms |
| 16 writers, own accounts, own calendars | 1053 | 0.95 ms |
| 16 writers, one unchecked internal account | 451 | 2.2 ms |

The shared calendar lock has no measurable cost. Writers on one internal account queue for its balance row and reach 1.4 times a single writer.

## Tool facts

### Postgres

- Logical decoding ignores row-level security; the initial table copy is a `SELECT` and would hit the policy.
- An inactive slot does not block `DROP DATABASE`; `WITH (FORCE)` removes it.
- With forced RLS and no tenant set, `UPDATE` and `DELETE` fail on the policy's `current_setting` before the permission check: a grant test sets a tenant.
- `ALTER TABLE ... ADD FOREIGN KEY` between forced-RLS tables fails in a migration (the check runs as the owner without a tenant); `NO FORCE` before and `FORCE` after works (00013).
- A partition has neither the parent's RLS flags nor its grants; through the parent, the parent's apply. `pg_publication_tables` lists a partitioned table once with `publish_via_partition_root`; without it, relation messages carry partition names and P9 fails.
- A row's `FOR SHARE` is granted while a `FOR UPDATE` waits; advisory locks queue in order (D13).
- `uuid_extract_timestamp` is accepted in a CHECK on a partitioned table. jsonb and text reject U+0000.
- `pgoutput` prints values in the session's form: the relay sets `timezone`, `datestyle`, `bytea_output` on the replication connection.
- `pg_logical_emit_message(false, prefix, '', true)` runs as the relay role without a grant; a walsender with nothing to send answers a status request with a keepalive reaching that message (`TestLag`). A `REPLICATION` role can create and advance slots on an ordinary connection.
- The relay was never refused its slot after a SIGKILL of its predecessor.
- Not checked: `COPY FROM` under RLS; whether a partition bound without a zone is read in the session zone (bounds are written with `+00`).

### sqlc, pgx, Go

- sqlc runs under `go tool` with `CGO_ENABLED=0`; generates `:exec` for a `SELECT ... FOR SHARE` run for its lock; one package per `sql` entry from a shared schema, with `omit_unused_structs`.
- sqlc v1.31.1: a query listing columns gets its own row type even if it lists all; `ON CONFLICT ... DO UPDATE ... RETURNING *` as `:one` returns the row both ways (`fees.Begin`); `UPDATE ... FROM t was ... RETURNING was.col` returns the old value; `10 ^ n` is `numeric`.
- pgx encodes `[]id.ID` as `uuid[]`, scans a NULL `text[]` to nil and `'{}'` to empty (the allow-list relies on it).
- `http.Server.Protocols` with `SetUnencryptedHTTP2` serves Connect gRPC; with TLS, `SetHTTP2` and `ServeTLS(l, "", "")`. A TLS 1.3 client without a certificate fails on its first request as `unavailable`, or as `canceled` when its write loses to the close (about one in six).
- Connect's JSON codec ignores unknown fields and answers over `WithReadMaxBytes` with `resource_exhausted`. protojson's spacing varies by build: tests parse answers.
- A tracer taken before `SetTracerProvider` records once it is set. The OTLP metric exporter sends at shutdown even with nothing recorded.
- `protoreflect`'s `WhichOneof` names the event type.
- `depguard` (golangci-lint v2) takes negated `files` patterns and `$test`.
- The last base64url character of an RS256 signature carries padding bits: a forging test changes an earlier one.
- htmx 2 puts a 303's target in the address bar; it cannot follow a redirect to another origin, so use `HX-Redirect` with 204. `http.CrossOriginProtection` passes requests without `Sec-Fetch-Site` and `Origin`.

### rapid

- `IntRange` favours its bounds; weight with `SampledFrom` over repeated values.
- `Repeat` draws action names with equal weight; the average run is 30 actions, changed with `flag.Set("rapid.steps", ...)` in `TestMain` (the Ledger's API tests use 50).

### River

- v0.51.2: the migration SQL is reachable through `rivermigrate.Migrator.GetVersion(n).SQLUp` (strip `/* TEMPLATE: schema */`). `Config.Test.Time` stubs timestamps but its loops use wall-clock timers, so River cannot follow an injected clock.
- As `core_app` it needs `SELECT`, `INSERT`, `UPDATE`, `DELETE` on its four tables and `USAGE` on its sequences. Unique jobs with `ByState` may include `discarded`.
- A snooze is not counted as an attempt; one shorter than the scheduler interval runs within the fetch interval (1 s).
- A client works only its configured queues, so two clients share one database.
- A job re-run from the queue under `scheduler:<job id>` replays and charges nothing (`TestFeesRunByThemselves`).

### Redpanda, franz-go, Dex, Docker

- franz-go v1.22.4: a batch that fails for good fails every buffered record of its partition, but later records are sent, hence one event per key at a time. `ConsumeResetOffset(AfterMilli(t))` with a pattern applies to topics found later. `kmsg.DeleteTopicsRequest` needs `Topics`; `TopicNames` alone deletes nothing on Redpanda v25.3.1.
- Dex v2.46.1: `client_credentials` with basic auth returns a JWT access token (`sub` is the base64 of a Protobuf with the client id, `aud` the client id, 24 h); `scope=openid` adds an ID token; other scopes are `invalid_scope`. `IDTokenVerifier` with `SkipClientIDCheck` verifies it. A static user's `sub` is stable across restarts; the password grant returns an ID token when `oauth2.passwordConnector` is `local`. Config is read at start only.
- Compose: a service with `network_mode: service:dex` resolves the other services' names and shares Dex's loopback. A new named volume takes the owner of the image's mount directory, so distroless `nonroot` writes `/run/cbs`.
- Docker Desktop OOM-kills Redpanda during repeated e2e runs (exit 137); tests then time out. `docker compose up -d redpanda` brings it back.
