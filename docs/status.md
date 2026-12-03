# Build status

What is built, what is next, and what differs from `implementation-plan.md`. The plan is the specification; this file is the state. Whoever finishes a chunk updates this file in the same change: tick the chunk, add its deviations, rewrite "Next".

To pick up the work: read `implementation-plan.md` sections 1 to 3 and the current step, then this file. Run `make up && make test` before changing anything.

## Step 1. Ledger

- [x] **Chunk 1. Scaffolding, platform, schema.** `go.mod` with pinned tools, `Makefile`, `compose.yaml`, buf and sqlc config. `platform/{clock,id,money,tenant,testdb}`. `ledger/db`: migrations 00001 to 00003 (all step 1 tables, forced RLS, grants, `ledger_events` publication), `Migrate`, `EnsurePartitions`. `ledger maintain`. Tests: schema rules, exact grant list per role, P3 (grants half), P8, partitions, publication. Reviewed by a second agent with mutation checks.
- [x] **Chunk 2. API and posting.** `api/proto/cbs/ledger/v1` and `api/gen`. sqlc queries. `ledger/internal/api`: Connect handlers, request validation, request hash, idempotency through `commands`, registry commands (`CreateCalendar`, `CreateAsset`, `SetAssetStatus`, `CreateEntity`, `DefineMetadataField`, `OpenAccount`), queries (`GetBalances`, `ListPostings`, `GetTransaction`, `GetCommand`). `ledger/internal/posting`: `PostTransaction` without holds, sweep and personal metadata. `ledger/internal/chain`: canonical form version 1 with frozen test vectors. `ledger/internal/model` and `monitor.Balanced`. Tests: rapid state machine (P1 for these commands, P2 and a recomputation of every hash after each step), P4 without reversal, K clients racing for one balance (part of P5), rejections, tenant boundary, month boundary. Eight mutations of the service code were each caught by a test. Not reviewed by a second agent.
- [x] **Chunk 3. Holds, reversal, constraints.** Proto and handlers for `SetAccountConstraints`, `CloseAccount`, `ReverseTransaction`, `CreateHold`, `AdjustHold`, `CaptureHold`, `ReleaseHold`, `ListHolds`. `ledger/internal/accounts` (balance lock, available, funds rule, constraints, close). `ledger/internal/holds` (create, adjust, release, the event and row writer, expiry worker `ExpireDue` and `RunExpiry`). `ledger/internal/posting`: capture and sweep inside `Post`, `Reverse`. `model/` and the rapid state machine cover every command (P1, P2, hash recomputation, hold event streams). Plain tests: hold lifecycle, blocked account, expiry over two tenants, constraints and close, reversal with P4 (20 concurrent reversals book one), P5 (8 clients against a reader; limit cut and block racing a debit), P7 (sweep, sweep race, overdrawn swept account, net change of 0), C22 (capture and hold of 0 on an overdrawn account). 21 mutations of the service code were run: all caught. The P4 race holds the balance lock until the racers queue, because on a cold pool they never overlapped. Not reviewed by a second agent.
- [x] **Chunk 4. Day close, chain verification, monitor.** Proto and handlers for `CloseDay` and `VerifyChain`. `ledger/internal/dayclose`. `ledger/internal/chain`: `VerifyAccount`, roots (`CutRoot`, `CutRoots`, `Root.Verify`, `VerifyRestore`), `Signer` with `KeySigner`, `RootSink` with `DirSink`. `platform/fieldcrypt` (AES-256-GCM, `KeyProvider`, `Static`); personal metadata fields go to `transaction_pii`. `monitor/`: `Balanced` over a window, `Accounts` (chain, balance, holds), `Partitions`, `Run`. The state machine has `close day`, personal fields, and P3's first-read check after every step. Plain tests: `TestCloseDay`, P11 (`TestCloseDayRacesPostings`, `TestCloseDayWaitsForPosting`), P6 (`TestVerifyChain`: 18 kinds of damage, each detected and repaired), P10 (`TestRedaction`), `TestRoots`, `TestMonitor`. 24 mutations of the service code were run: all caught. P11 found that the plan's calendar row lock starves `CloseDay` (D13). Not reviewed by a second agent.
- [x] **Chunk 5. Binary and publication.** `ledger/app` (`New`, `Run`, `Addr`, `Close`, `CreateTenant`): the handler on a loopback listener, `holds.RunExpiry`, and loops around `chain.CutRoots` and `monitor.Run`. `ledger serve` and `ledger admin create-tenant` in `ledger/cmd/ledger`. `platform/telemetry` (`Setup`: slog as JSON, OTLP/HTTP traces and metrics) and the counter `ledger.monitor.passes`. P9 (`TestLogicalDecoding`, through `pglogrepl` as `ledger_relay`). B1 (`BenchmarkPostTransaction`, `make bench`; results under "B1 results"). `make demo-ledger` (`ledger/cmd/ledger-demo`). `.github/workflows/ci.yml`, `depguard` rules in `.golangci.yml`, `govulncheck` pinned. Tests: `TestRun` (API over Connect and gRPC, a personal field, hold expiry, a signed root in the sink, monitor passes counted as ok and as violation, clean stop), `TestNewRefuses`, `TestCreateTenant`, `TestParseFieldKeys`, `TestSetupExports`. 24 mutations of the new code were run: 21 caught at once, 2 survived and got a test (handler built without keys; meter provider not installed), 1 is equivalent (the empty root key path is refused twice). 2 mutations of the publication (no `publish_via_partition_root`; `balances` not published) fail P9. The CI workflow has never run: the branch is not pushed (G26). Not reviewed by a second agent.

Chunks 2 to 5 are a proposed split, not confirmed by the user.

## Step 2. Core: account lifecycle and a current account

Split confirmed by the user on 2026-12-03. Chunk 1 is built on branch `core-chunk-1`, off `ledger-chunks-1-3`; chunk 2 on `console-chunk-2`, off `core-chunk-1`; chunk 3 on `transport-chunk-3`, off `console-chunk-2`; chunk 4 on `identity-chunk-4`, off `transport-chunk-3`. None is pushed.

- [x] **Chunk 1. Core spine.** `compose/initdb/02-core.sql` (`core_owner`, `core_app`, `cbs_core`). `core/db`: migrations 00001 and 00002 (`tenants`, `products`, `product_versions`, `accounts`, `account_ledger_accounts`, `account_state_history`, `internal_accounts`, `posting_rules`, `intents`, `command_log`; forced RLS, grants). One module per group of tables under `core/internal`, each with its own sqlc `store`: `tenants`, `products`, `accounts`, `postingrules`, `intents`, `commandlog`; plus `ledgerclient` and `api`. `api/proto/cbs/core/v1`: `OpenAccount`, `PostTransaction`, `GetAccount`, `GetBalance`, `ListTransactions`. `core/app` (`New`, `Run`, `Recover`, `BootstrapTenant`), `core serve`, `core maintain`, `core admin bootstrap-tenant`. `e2e/`: Core against a real Ledger, each on its own database, with a faulty link between them. `make demo-core` (`core/cmd/core-demo`), in CI. `depguard`: `core/app`, one rule per module's `store` (D20), test helpers in tests only. Tests: `TestOpenAndPost` (the full posting set at the Ledger, replay, same key with another payload or command), `TestRejectionsAndErrors` (also another tenant and an unknown one), `TestCrashBetweenIntentAndOutcome` (request lost or response lost, each completed by recovery and by a replay, for opening and posting), `TestConcurrentSameKey` (20 clients, one booking), `TestSecurity` of the schema, `TestNewRefuses`. Every e2e test ends with `ledger/app.CheckInvariants`. 5 mutations of `core/internal/api` were run: 4 caught at once, 1 survived (the outcome applied twice) and got `TestConcurrentSameKey`. Not reviewed by a second agent.
- [x] **Chunk 2. Thin console.** `console/app` (`New`, `Run`, `Addr`): templ pages and htmx over `cbs.core.v1.CoreService`, no database, loopback only. Screens: find an account by id, open a current account, the account page with balance, a form for `DEPOSIT` and `WITHDRAWAL`, and the postings. A rejection is shown as the command's outcome. The actor is a selector (maker or checker) kept in a cookie and sent as `meta.actor`; the tenant is configuration; chunk 4 replaces both. Every form carries an idempotency key made when it is rendered. `console/cmd/console` is the binary. `devstack/` starts Ledger and Core as processes; `make demo-core` and `make run` (`console/cmd/console-dev`) share it. `templ` is a pinned tool and part of `make gen`; htmx 2.0.4 is one embedded file. `depguard`: `console/app` from `console/cmd` and `e2e` only; `console/` imports no service and not the Ledger's API. Tests: `TestConsole` in `e2e/` against a real Core and Ledger (open, deposit, withdrawal, a rejected withdrawal on the page, the open form and the deposit form each sent twice and executed once, the actor at the Ledger, a refused amount keeping its key, a cross-site post refused, unknown and malformed account ids; entries asserted through Core), `TestNewRefuses`. 6 mutations of `console/app` were run: all caught. `make run` was clicked through in a browser by hand (G45). Not reviewed by a second agent.
- [x] **Chunk 3. Service transport.** `platform/mtls`: `Files` (TLS 1.3 server and client configuration from a CA, a certificate and a key), `Allow` (caller to operations, as HTTP middleware), `WriteDevCA`. `platform/telemetry.Interceptor`: a span per call, on client and server, one trace across services. `api.NewHandler` and Core's `Service.Handler` take Connect handler options; both apps pass the span interceptor, and so does Core's Ledger client. `ledger/app`: `Config.TLS` and `Config.Allow`; a non-loopback address only with TLS; `Config.MonitorDSN`. `core/app`: `Config.LedgerTLS`, also for `BootstrapTenant`; `LedgerOperations`. Flags and environment variables for all of it in `ledger serve`, `core serve` and `core admin bootstrap-tenant`. An error the Ledger does not know is logged and answered as `internal error` (G10 closed). `devstack` and `e2e` run Core to the Ledger over mutual TLS with the minimal allow-list. Tests: `TestAllow` and `TestParseAllow` (`platform/mtls`), `TestTLS` (the Ledger on `0.0.0.0`: no certificate, a certificate of another CA, a caller off the list, an operation off the list are refused and execute nothing; gRPC over TLS), `TestNewRefuses` (four more cases), `TestMonitorDatabase`, `TestUnknownErrorHasNoText`, `TestInterceptor`, `TestTrace` in `e2e` (Core's handler, Core's call, the Ledger's handler in one trace). 14 mutations were run: all caught. Not reviewed by a second agent.
- [x] **Chunk 4. Staff identity.** Dex in `compose.yaml` (`compose/dex/config.yaml`: maker, checker, outsider and demo users, the console as client). Core migration 00003: `staff_roles` (Q16) and `read_audit`. `core/internal/authz`: the bearer token checked with `go-oidc`, the caller's tenant and role from `staff_roles`, the table of which role may call which operation. `core/internal/readaudit`. The caller's subject is the actor in `command_log`, `intents`, `account_state_history` and at the Ledger; `CommandMeta.actor` is gone from Core's API. `core admin set-staff-role`. The console signs staff in with the authorisation code flow, keeps the ID token in a cookie and sends it to Core; its actor selector and tenant setting are gone. `devstack` gives the dev users their roles; `make run` prints whom to sign in as. Tests: `TestAuthorisation` (every operation of the service descriptor by maker, checker, a user without a role, no token, a token for another client, a changed signature, not a token, another scheme, each with the old tenant header; then the command log), `TestReadAudit`, `TestConsole` (sign-in through Dex's form, sign-out, a made-up cookie, htmx sent to sign in, checker and outsider), `TestConsoleCallbackOfAnotherBrowser`, `TestSecurity` and both `TestNewRefuses` extended. 13 mutations were run and caught; the nonce check has no test (G55). `make run` was signed in to and used as the maker in a browser by hand. Not reviewed by a second agent.
- [ ] **Chunk 5. Lifecycle and maker-checker.** `approvals`, `party_roles`, activation behind the party-status flag, block, unblock, overdraft limit, manual adjustment, closure as a process. A console screen for each. Tests: a maker cannot approve their own request; closure reaches zero balance with no holds.
- [ ] **Chunk 6. Scheduler.** River through goose, the recovery job, the stuck-intent and failed-job queues with repair in the console, `calendars`, `calendar_days`, the close-day driver, day-close status. Test: a stuck intent appears in its queue and is resolved there.
- [ ] **Chunk 7. Fees.** The monthly fee run, `fee_charges`, the four insufficient-funds options, pro rata at closure. Fee golden files across month ends. The step's "Done when" as a demo in CI.

Q14 and Q15 were confirmed by the user on 2026-12-03 and are built as proposed. The other questions each have a proposal the user has not confirmed. The number in brackets is the chunk it blocks.

- Q14 (1) Contract tests need Core's tests to start a Ledger, but `ledger/app` may be imported from `ledger/cmd` and `sim` only. Proposal: a top-level `e2e/` package with the same `depguard` exception as `sim`.
- Q15 (1) Who creates the Ledger's reference data. Proposal: `core admin bootstrap-tenant` creates calendar, asset, entity, internal accounts and posting rules on both sides.
- Q16 (4) Dex static users carry no tenant or role claims. Confirmed by the user on 2026-12-03 and built: a `staff_roles` table in Core keyed by subject, which the plan's table list lacks.
- Q17 (5) Which commands need a checker. Proposal: open account, unblock, limit change, manual adjustment, party role change, close.
- Q18 (5) Where the party-status flag lives and who sets it. Proposal: a `SetPartyStatus` command and a column on the party's row; `tenant_flags` stays release flags.
- Q19 (5) The closure payout needs a rail, which is step 3. Proposal: closure waits in `closing` until an adjustment or transfer brings the balance to zero.
- Q20 (6) Cut-off time and time zone of a business day, which the book has not written. Proposal: a time and an IANA zone on Core's calendar.
- Q21 (6) River's migration SQL export, and whether its scheduling follows the injected clock. Unverified; tests call the workers directly either way.
- Q22 (7) The fee's due date. Proposal: the first business date after month end, with the job idempotent on account and period.
- Q23 The outbox's payloads are the step 3 event contract and nothing reads it in step 2. Proposal: move the table and the package to step 3, as a deviation.

Rule from C21 for chunk 5: `SetAccountConstraints` replaces all constraints, so Core sends the full set under its own lock on the account row. Otherwise a block and a limit change that race lose one update.

Steps 3 to 10: not started.

## Next

Step 1 is built. What its "Done when" still lacks:

- The user's review of the canonical hash form (Q2, R1), with the root hash and the stored form of a personal field (C34, C35). Open before the first migration is merged.
- The user's review of D13, which replaces a locking rule of the plan.
- A CI run. The workflow exists and each of its commands passed locally; it runs for the first time when the branch is pushed (G26).
- The user's review of the decisions C1 to C46 and of the chunk split.

Applied on 2026-12-03 at the user's request, after the review (version 1 changed in place, since nothing is merged):

- Hash form: a tag is the first field of each kind of hash (field, metadata, header, posting, root, request), and the header hash covers `causation_id`. `FieldHash` is length-prefixed like the others. `TestGolden` has new vectors and one for the root.
- The idempotency lock key has the namespace `':command:'`. Before, a key of `:calendar:<id>` took that calendar's exclusive lock (`TestIdempotencyKeyIsNotACalendarLock`).

Review findings of 2026-12-03, proposed and not decided by the user:

- C34: one key for all tenants with random nonces limits a key to about 2^32 fields. The stored form stays; per-tenant keys and rotation are a step 10 item.
- Chunks 2 to 5 have had no review by a second agent.

Then step 2, chunk 5 (lifecycle and maker-checker: `approvals`, `party_roles`, activation, block, unblock, overdraft limit, manual adjustment, closure, a console screen for each). It is blocked on Q17 (which commands need a checker), Q18 (the party-status flag) and Q19 (closure without a rail); each has a proposal the user has not confirmed. Chunk 5 gives the checker something to do: until then a checker reads only (C70), and the console shows a checker forms that Core refuses (G56). Still open for the user: C57 (amounts in the smallest unit), G42 (`make run` makes a tenant per run and moves maker and checker to it), the transport decisions C62 to C67 and the identity decisions C69 to C76. Core's listener is still plain and loopback only (D35): tokens cross it in clear.

## Deviations from the plan

- D1 Roles are created by the superuser in `compose/initdb/01-ledger.sql`, not in goose. Roles are cluster objects, the owner must exist before it migrates, and it cannot grant `REPLICATION`. Grants are in migration 00002.
- D2 `ledger maintain` runs the migrations and then creates partitions. The plan names no migrate command.
- D3 goose is used as a library only; no goose CLI is pinned. No Down migrations.
- D4 `ledger_redaction` has column `SELECT` on `(tenant_id, transaction_id, field)` of `transaction_pii`, which `DELETE ... WHERE` needs. It cannot read `ciphertext`.

- D5 Steps 1 and 7 of the posting transaction (advisory lock, lookup and insert in `commands`) are in `ledger/internal/api` (`service.run`), not in `posting`. They are the same for every command, and the stored response and the request hash are API forms. `posting.Post` is steps 2 to 5 and runs in the same database transaction.
- D6 No `assets/` package. The registry commands, `OpenAccount` included, are one insert each and live in the handlers. `accounts/` exists since chunk 3 (D10).
- D7 `platform/id` gained `NewAt(time.Time)`. `transactions` gained `hash_version` and a CHECK (S1, S2 below). The plan's table of columns does not list either.

- D8 `open_holds` gained `last_event_seq`, which the plan's column list lacks. `event_seq` of the next event is read from it under the balance lock, as `seq` is from `balances.last_seq`, instead of a scan of `hold_events` over all partitions.
- D9 `CaptureHold` is `posting.Post` with `Input.Capture`, not a function of `holds/`. A capture is a posting transaction, and `posting` already imports `holds` for the sweep, so `holds` cannot import `posting`. `holds` exports the two steps every hold change is made of: `Shift` (in memory) and `Record` (event and `open_holds` row).
- D10 `accounts/` holds what the commands on an account share (`Lock`, `Available`, the funds rule `Short`, the rejection reasons of more than one package) besides `SetConstraints` and `Close`.
- D11 The locking rule says `accounts` and `open_holds` are read only after the balance lock. Two reads come before it, both of values that never change: a hold command finds its calendar through `accounts.asset_id` in the statement that locks the calendar (the request names no asset), and the expiry worker lists the accounts that have expired holds. Everything else is read after the lock; the worker claims its rows after it.
- D12 `platform/tenant.Router` gained `Pools()`, for jobs that span tenants.

- D13 The calendar lock is an advisory lock, not a row lock: shared (`pg_advisory_xact_lock_shared`) for posting and hold commands, exclusive for `CloseDay`, keyed by tenant and calendar. The plan says `FOR SHARE` and `FOR UPDATE` on the calendar row. PostgreSQL grants `FOR SHARE` past a waiting `FOR UPDATE`, so postings that overlap starve the close: in the first run of P11 the first `CloseDay` waited 336 ms, until all 120 postings were done. Advisory locks queue in order. The business date is read in a statement after the lock, because the locking statement's snapshot is older than a close it waited for. `CloseDay` holds one calendar lock and takes nothing after it, so the order of the shared locks cannot deadlock.
- D14 Verification and roots are in `chain/` as the plan's layout says, so `chain` now imports `store`. `chain.go` stays free of the database. `posting.StoredField` is an alias of `chain.StoredField`.
- D15 `store.EachTenant` (hand-written, in the sqlc output package) is the loop over active tenants for the root job and the monitor. `holds.ExpireDue` keeps its own loop.
- D16 `chain.CutRoots` and `monitor.Run` are single passes without a ticker loop; `ledger serve` (chunk 5) schedules them. No `VerifyChain` over a tenant: the query takes one account, the monitor takes a sample.
- D17 `api.NewHandler` and `posting.Post` take a `fieldcrypt.KeyProvider`. With nil, a personal field is refused with `unimplemented` as before, and `VerifyChain` leaves personal values unchecked.

- D18 CI starts Postgres with `make up` (Docker Compose), not as a service container (T9). A service container takes no command arguments (`wal_level=logical`) and starts before the checkout, so it cannot mount `compose/initdb`.
- D19 `make demo-ledger` runs a Go program, `ledger/cmd/ledger-demo`, which the plan's layout does not list. It builds the binary, runs `maintain`, `admin create-tenant` and `serve` as processes, and sends JSON with `net/http`. A shell script would need `curl` and a JSON tool; the plan installs nothing besides Go and Docker. It checks each result and exits non-zero, so CI runs it as the test of the binary.
- D20 `depguard`: `ledger/app` may be imported from `ledger/cmd`, `ledger/app` and `sim` only, as the plan says. Added: `platform` imports neither a service nor `api`. The plan's rule for Core's `store` packages waits for Core. An import that also creates a cycle is reported as a type error, not by `depguard`.
- D21 Telemetry is the setup and one counter. No `otel-lgtm` container in `compose.yaml` yet (the plan lists it under "later"), and no spans or request metrics: `api.NewHandler` takes no interceptor. `traceparent` is stored as before.
- D22 `buf breaking` in CI compares with the base branch and is skipped while that branch has no `api/proto`, which is the case for `main` today. `govulncheck` is a CI step and not part of `make lint`, because it fetches the vulnerability database.
- D23 `ledger maintain` stays in `cmd`; `app` has the service and `CreateTenant`. `admin create-tenant` inserts through a sqlc query, `store.CreateTenant`.

- D24 `ledger/internal/ledgertest` moved to `ledger/ledgertest`, and Core has `core/coretest`: the end-to-end tests need a migrated database of each service and cannot import an `internal` package. `depguard` allows both, and `platform/testdb`, in test files only.
- D25 `e2e/` is a top-level package of test files (Q14). It may import `ledger/app` and `core/app`, like `sim`. The contract tests between Core and Ledger are here; Core has no test that fakes the Ledger.
- D26 `ledger/app.App` gained `CheckInvariants`, one monitor pass, which the scheduled pass now calls. The monitor is internal to the Ledger and every end-to-end test has to end with it.
- D27 Core has two roles, `core_owner` and `core_app`. The plan's four per database: `core_relay` and `core_redaction` arrive with the outbox and the first personal data.
- D28 The intent, the Ledger call and the outcome are orchestrated in `core/internal/api` (`Service.run`, `Service.complete`), not in `intents`, for the reason of D5: response forms are API forms. `intents` holds the table and `Recover`, which calls back into the API to complete.
- D29 No `products/currentaccount` package yet: the product is a row (`products.kind = current_account`) until chunk 7 gives it behaviour. No `outbox`, `scheduler`, `authz`, `approvals`, `readaudit` or `calendar` yet; each has its chunk.
- D30 The recovery job is a ticker in `core/app.Run` (every 30 s, intents pending for a minute), marked `shortcut:`. River takes it over in chunk 6.
- D31 The console's code is in `console/app`, which the plan's layout does not list (it names `console/cmd/console` only). Its handler tests need a running Core and Ledger, and only `e2e/` may import both `app` packages, so the tests are `e2e/console_test.go` and the console exports one package for them, as the services do. Handlers, pages and the embedded htmx file are that one package; there is no `console/internal`.
- D32 `devstack/` is a top-level package the plan does not list: what `core-demo` did to build, migrate, create a tenant and serve, moved there so that `make run` does not copy it. It imports the standard library only. `ledger-demo` keeps its own, older copy for the Ledger alone.
- D33 `make run` is a Go program, `console/cmd/console-dev`, for the reason of D19.
- D34 The actor is sent as `meta.actor`, the field Core's commands already have. The chunk list said "as a header".
- D35 Mutual TLS is on the Ledger's listener only. Core's own listener stays plain and loopback only: its callers are the console and, from step 3, the Gateway, and chunk 4 gives it staff tokens. The console's calls to Core carry no certificate.
- D36 The allow-list is HTTP middleware around the handler (`mtls.Allow.Handler`), not a Connect interceptor: the caller's certificate is on the `http.Request`, which an interceptor does not see. The interceptor option of D21 exists and carries the spans.
- D37 The dev CA is a function, `mtls.WriteDevCA`, which `devstack` and the tests call; there is no command of its own. `make run` and `make demo-core` make a CA per run in their temporary directory.
- D38 The span interceptor is 20 lines in `platform/telemetry`, not the `otelconnect` module. It covers unary calls, the only kind the APIs have. Still no request metrics and no `otel-lgtm` container (D21).
- D39 `CommandMeta.actor` is removed from Core's API (field 2 reserved): the actor is the caller. A breaking change against chunk 1, made while `main` has no contract to break.
- D40 The role check is in the HTTP wrapper of `Service.Handler`, by operation name, where the caller is established; not a Connect interceptor (as D36). `authz` has a sqlc `store` of its own for `staff_roles`, and `readaudit` one for `read_audit`, each with its `depguard` rule.
- D41 The tests use the Dex of `make up`, not an issuer of their own: API tests get a token with the password grant, the console test fills in Dex's form. `make test` needs Dex running, like Postgres. A token that has expired is not tested; `go-oidc` checks it.
- D42 Core no longer uses `tenant.HeaderResolver`; the Ledger does, behind mutual TLS.

## Decisions the plan left open

Made during the build, not confirmed by the user.

- C1 CHECK value sets: `tenants.status` (active, suspended), `assets.rounding` (half_even, half_up, down, up), `assets.status` (active, delisted), `metadata_fields.type` (string, integer, decimal, boolean, date, timestamp), `metadata_fields.classification` (personal, non_personal), `accounts.status` (open, closed). `assets.class` is from the book.
- C2 Column types: `idempotency_key`, `actor`, `correlation_id`, `causation_id`, `traceparent` are text; `response` is bytea; `metadata` and `metadata_field_hashes` are jsonb; `rank` is integer; `type_code_allowlist` is text[] with NULL meaning all.
- C3 Foreign keys only between registry tables. None from the partitioned append-only tables.
- C4 Indexes beyond the primary keys: `postings(tenant_id, transaction_id)`, `transactions(tenant_id, reverses_transaction_id)` partial, `open_holds(tenant_id, account_id)`, `open_holds(tenant_id, expires_at)` partial. `entities.code` is unique per tenant.
- C5 `money.Amount` is a signed count of minor units without the asset. `Parse` accepts only the canonical integer form (API and hash form); `ParseDecimal` and `Format` take the scale.
- C6 sqlc maps `uuid` to `id.ID` and `numeric` to `money.Amount`.

- C7 Every command is idempotent through `commands`, the registry commands included. Ids of new objects are generated by the Ledger and returned.
- C8 `CommandMeta` (idempotency key, actor, correlation id, causation id) is a field of every command; `traceparent` is the HTTP header. The request hash covers the command type and the payload, not the meta. A replay with another correlation id returns the stored response.
- C9 Same key with another payload or another command: Connect code `already_exists`.
- C10 (widened by C20 in chunk 3) Only `PostTransaction` has business rejections. A rejection is a normal response with `rejection_reason` set, stored and replayed like any other. Reasons, checked in this order, each over all postings: `account_not_found`, `account_closed`, `entity_mismatch`, `asset_mismatch`, `unbalanced`, `debits_blocked`, `credits_blocked`, `type_code_not_allowed`, `insufficient_funds`. Everything else (malformed request, undefined metadata field, failed registry command) is a Connect error and leaves no `commands` row, so the key can be used again.
- C11 (replaced by C22 in chunk 3) Funds check: per checked account, only if the transaction lowers its balance; then `available` after all postings must be at least the highest `min_available` of its debit postings (0 if none). A net credit to an overdrawn account is accepted.
- C12 `value_date` and `min_available` are per posting. `value_date` defaults to the business date.
- C13 Calendars are locked through the asset ids the request names, before the balance locks; the asset check then proves they are the accounts' assets. `accounts` is read only under the balance lock.
- C14 Metadata: the API takes `map<string,string>` with values already in the form of the field's type (integer and decimal without leading zeros, `true`/`false`, `YYYY-MM-DD`, RFC 3339 in UTC); the value is hashed as given. A string must not contain U+0000. `transactions.metadata` stores `{field: {value, salt}}` for non-personal fields, because the plan names no place for their salt. `metadata_field_hashes` is `{field: hex}`. A personal field is refused with `unimplemented` until field encryption exists (chunk 4).
- C15 A metadata field cannot be redefined. A delisted asset refuses `OpenAccount`; postings on its accounts are not affected (the book's delisting procedure is a product process).
- C16 Commands need an active tenant in `tenants` (`permission_denied` otherwise). Queries rely on row-level security only.
- C17 `commands.response` is the serialised Protobuf response message. `GetCommand` returns it as bytes.
- C18 Limits: idempotency key 1 to 255 bytes, 1000 postings per transaction, 1000 accounts per `GetBalances`, page size 100 by default and 1000 at most.
- C19 (replaced by C36 in chunk 4) `monitor.Balanced` scans the whole tenant.

- C20 Rejections: every refusal that depends on the state of an account, hold or transaction is a stored rejection (`rejection_reason` in the response, `outcome = rejected`), for all seven commands of chunk 3. This widens C10. New reasons: `hold_not_found` (not an open hold of the named account), `capture_exceeds_hold`, `transaction_not_found`, `already_reversed`, `balance_not_zero`, `holds_open`. A malformed request stays a Connect error.
- C21 `SetAccountConstraints` replaces all constraints at once: both block flags, the allow-list (absent: all type codes; present and empty: none), the credit limit (empty: 0) and the sweep hold. Core has to restate what it wants to keep.
- C22 Funds rule, replacing C11: a checked account rejects a change only if it lowers `available` and leaves it below the floor (0, or the highest floor given). C11 said "lowers its balance"; the two differ once holds exist. Consequences: a capture is accepted on an overdrawn account (it takes what the hold reserved), a hold of amount 0 and a lowered hold are always accepted, and the sweep raise needs no exemption of its own.
- C23 Sweep flag: `accounts.sweep_hold_id` is set with `SetAccountConstraints` and must be an open hold of that account, of any kind. A transaction's net credit to the account (credits minus debits in that transaction, if positive) raises the hold: one `adjusted` event with the `transaction_id`. The flag is cleared in the transaction that ends the hold (release, expiry, capture with release).
- C24 A hold may have amount 0, at creation and after an adjust or capture. It stays open (the book's seizure hold waits for credits at 0) and it blocks `CloseAccount` with `holds_open`.
- C25 `AdjustHold` sets the new amount, not a difference, and changes nothing else. There is no command to change `expires_at`, `rank`, `reason` or `external_ref`.
- C26 `AdjustHold`, `CaptureHold` and `ReleaseHold` name `account_id` and `hold_id`, so the balance can be locked before `open_holds` is read.
- C27 `CaptureHold`: `amount` must equal the sum of the debit postings on the held account (`invalid_argument` otherwise). `remainder` is an enum that must be set: `RELEASE` ends the hold (`captured`, then `released` if something was left), `KEEP` leaves it open, also at 0. `transactions.hold_id` and the header hash carry the hold. Rejections in order: those of a posting up to the allow-list, `hold_not_found`, `capture_exceeds_hold`, `insufficient_funds`.
- C28 `ReverseTransaction`: the reversal has the original's type code, no metadata, the original's value dates and the current business date; its postings follow the original's by account id and seq. It is subject to closed accounts, block flags and the allow-list. `overdraw` must be set: `REJECT` runs the funds check, `FORCE` skips it. A rejected reversal leaves the original reversible. A reversal can itself be reversed. Reversing a capture does not restore the hold; a credit of a reversal is swept like any other.
- C29 Expiry: a hold expires when `expires_at <= now` of the injected clock, in the worker's next pass; until then it counts and can be captured. `expires_at` need not be in the future and is truncated to microseconds. Only active tenants; one transaction per account; the event's actor is `ledger:hold-expiry`; no `commands` row. `RunExpiry` waits on a wall-clock ticker between passes.
- C30 `SetAccountConstraints` and `CloseAccount` take no calendar lock; the plan names it for posting and hold commands only.
- C31 `ListHolds` returns the open holds of one account, without pages. `GetTransaction` returns `reverses_transaction_id` and `hold_id`; `GetCommand` returns `hold_id`, which is set on an accepted hold command.

- C32 `CloseDay`: `calendar_not_found` and `business_date_not_current` are stored rejections (C20). A next date that is not later than the date being closed is `invalid_argument`. The response carries the new current date. The Ledger does not know holidays: the next date is whatever Core sends.
- C33 `VerifyChain` takes one account and checks its whole chain from seq 1 in pages of 1000, in one transaction: seq without a gap, `balance_after` as the running sum, each posting hash over the recomputed header, each stored metadata value against its field hash, metadata and header hash against the transaction row, the head (`last_seq`, `last_hash`) and `booked`. A chain that does not verify is a normal response with `valid = false` and a text; an unknown account is `not_found`. The head is read first, so postings booked during the check are beyond it.
- C34 A personal field is stored as `nonce || AES-256-GCM(salt || value)`. The GCM associated data is tenant id, transaction id and field name, so a ciphertext does not open in another row. `KeyProvider` has `Current` (key id and key for new values) and `Key` (by id, for stored ones); keys are not per tenant. `GetTransaction` does not return personal fields; nothing in the API does.
- C35 Root: the manifest is every account of the tenant (an account without postings has seq 0 and the zero hash), read in one statement. `root_hash` is SHA-256 over hash version, tenant id, `cut_at` in microseconds, the number of accounts, then account id, `last_seq` and `last_hash` of each, length-prefixed as in the chain. The signature is Ed25519 over the root hash; `key_id` is the first 8 bytes of the SHA-256 of the public key, in hex. The row and the sink write are in one transaction: a sink failure rolls the row back. `DirSink` writes `<dir>/<tenant id>/<root id>.json`, once. `VerifyRestore` checks signature, root hash, and each account's hash at the manifest's seq.
- C36 Monitor: `Balanced` checks transactions booked inside a window (`booked_at >= since`) and all balances; `Accounts` checks the given accounts; `Run` takes a random sample per tenant (`ORDER BY random()`, marked `shortcut:`) and checks that partitions exist for the current month and the next two. A broken invariant is an error that wraps `ErrViolation`. No metrics yet (`platform/telemetry` is chunk 5).

- C37 Configuration of `ledger serve`: flags `-addr`, `-root-key-file`, `-root-dir`, each with an environment variable as its default (`LEDGER_ADDR`, `LEDGER_ROOT_KEY_FILE`, `LEDGER_ROOT_DIR`); the default address is `127.0.0.1:8080`. Secrets come from the environment only, so they are not in the process list: `LEDGER_APP_DSN`, and `LEDGER_FIELD_KEYS` as `id:hex,id:hex` with 32-byte keys, the first being the key for new values. An error about a key names the entry's position, never its content.
- C38 `app.New` refuses a listen address that is not `localhost` or a loopback IP, and a configuration without field keys, root key file or root directory. Field encryption is not optional in the binary, although `api.NewHandler` accepts nil (D17).
- C39 Schedule, as `app.Config` fields without flags: hold expiry every second, a root cut every hour, a monitor pass every minute over a sample of 100 accounts per tenant and the transactions of the last hour. Each job runs one pass at start, so every restart cuts a root. The monitor reads the primary.
- C40 The listener serves HTTP/1.1 and HTTP/2 without TLS (h2c), so Connect, HTTP/JSON and gRPC all work. `SIGINT` or `SIGTERM` stops it: requests in flight get 10 seconds, then the jobs end and the pool closes.
- C41 The monitor's metric is one counter, `ledger.monitor.passes`, with the attribute `result`: `ok`, `violation` (an invariant is broken) or `error` (a check could not run). No attribute per tenant or per check; the log line of a failed pass carries the detail. Telemetry is exported over OTLP/HTTP only when `OTEL_EXPORTER_OTLP_ENDPOINT` is set; logs always go to stderr as JSON.
- C42 `app.Config` names the signer and the sink by path (`RootKeyFile`, `RootDir`), because `chain` is internal and the simulator could not build a `chain.Signer`. The key provider is a value of `fieldcrypt.KeyProvider`; the clock can be injected.
- C43 `ledger admin create-tenant` generates the id, inserts the tenant as `active` and prints the id. There is no command to suspend a tenant.
- C44 P9 reads a temporary slot with `pgoutput` protocol version 1 as `ledger_relay`. It asserts, per decoded transaction: commit positions rise; only the five parent table names occur (postings are booked in two months); exactly one `commands` row with a new key; at most one `transactions` row, never seen before; its postings equal `GetTransaction`; its `balances` rows equal the balances of the command's response; `seq` per account arrives as 1 to n, which orders 8 racing transactions. All transactions of the database are in the stream, and the ones sent one after another arrive in that order.
- C45 B1 posts two-posting transfers through the handler over HTTP, with a pool of 32 connections, in four shapes: one writer; 16 writers with accounts of their own on one calendar; the same with a calendar and asset per writer (the difference is the cost of the shared calendar lock); 16 writers debiting one unchecked account.
- C46 CI is one job on pushes to `main` and on pull requests: generated code without diff, `make lint`, `buf breaking`, `govulncheck`, `make up`, `make test`, `make test-prop`, `make demo-ledger`. Actions are pinned by major version, not by commit.

- C47 Core's command path. Transaction 1: the idempotency lock (`':command:'` namespace, as in the Ledger), a lookup in `command_log`, a lookup in `intents`, then the command's own checks. A refusal that needs no Ledger call is written to `command_log` at once. Anything else becomes an intent holding the serialised Ledger request, whose key is `core:<intent id>` and whose causation id is Core's idempotency key. The Ledger is called after the commit. Transaction 2: the lock again, the outcome in Core's tables, the `command_log` row and the intent as done. A replay returns the stored response; a replay of a command whose intent is pending completes it; the same key with another command or payload is `already_exists`.
- C48 A failed or unanswered Ledger call is Connect code `unavailable` to Core's caller, without the Ledger's error text; the intent stays pending. An error of Core's own database is `internal` without its text and is logged (the form G10 asks of the Ledger).
- C49 Rejections of Core, stored like the Ledger's (C20): `product_not_found`, `account_not_found`, `account_not_active`, `type_code_unknown`. A rejection of the Ledger, such as `insufficient_funds`, is passed on as the command's outcome. An unknown account is `not_found` for a query.
- C50 Amounts in Core's API are integer strings in the smallest unit, as in the Ledger. Core does not know an asset's scale; the plan's "decimal strings" wait for Core's asset commands (step 3) or for the console to need them (chunk 2).
- C51 Core's request hash is written by hand like the Ledger's (`commandlog.Hash`): tag, command type, payload fields in `.proto` order, length-prefixed. Core cannot import the Ledger's encoder.
- C52 An account is `opening` between the intent and the Ledger's answer, then `active`. `accounts.Get` does not find it while `opening`. `account_state_history` has both rows. The status set in the CHECK also has `pending`, `closing` and `closed` for chunk 5.
- C53 A posting rule (`posting_rules`) has one customer side and one internal account by code; the internal account is found for the account's asset and entity. `PostTransaction` posts two postings. Transfers between customers and rules with more postings are not built.
- C54 The bootstrap template (Q15): calendar at today's date, asset `EUR` (scale 2, half even), entity `MAIN`, an unchecked `cash_clearing` account, product `current_account` version 1, rules `DEPOSIT` and `WITHDRAWAL` with GL codes `1000` and `2000`. Ledger keys are fixed (`core-bootstrap:<step>`), so a run that stopped half way can be repeated on the same day; a tenant that has the product is left alone.
- C55 `core serve`: flags `-addr` (`CORE_ADDR`, default `127.0.0.1:8081`) and `-ledger-url` (`CORE_LEDGER_URL`, default `http://127.0.0.1:8080`); `CORE_APP_DSN` and `CORE_OWNER_DSN` from the environment. `app.New` refuses a listen address that is not loopback: the tenant header and the actor are trusted until chunk 4.
- C56 `GetBalance` takes one account (the proposal said `GetBalances`). `ListTransactions` returns the account's postings from the Ledger, newest first, without type code or counterparty.
- C57 Amounts in the console (decides C50 for chunk 2): shown and typed as integers in the asset's smallest unit, and the page says so. Core's API and schema are unchanged. The alternative, scale and asset code in Core's responses, needs an asset table in Core, which is step 3's asset commands; a scale in the console's configuration would copy reference data. Not confirmed by the user.
- C58 Pages: `GET /` (find, open), `GET /accounts?id=` redirects to `GET /accounts/{id}`, `POST /accounts` opens and redirects to the account, `POST /accounts/{id}` posts and answers with the account page, `POST /actor` sets the cookie. `hx-boost` on the body sends links and forms through htmx; without JavaScript the same forms work. Status: 200 for an accepted or rejected command, 422 for a request Core calls malformed (with Core's text), 404 for an unknown account, 409 for a key Core has seen with another payload, 502 when Core does not answer. htmx is configured to show a page with an error status.
- C59 The idempotency key is `crypto/rand.Text`, in a hidden field, new for every rendered form. After an error of Core the form comes back with the same key and values, so sending it again is the same command; after an outcome or a 409 it has a new key. Pages are `no-store`, so the back button does not show a used form.
- C60 `console`: flags `-addr` (`CONSOLE_ADDR`, default `127.0.0.1:8082`), `-core-url` (`CONSOLE_CORE_URL`, default `http://127.0.0.1:8081`), `-tenant` (`CONSOLE_TENANT`). `app.New` refuses an address that is not loopback. `http.CrossOriginProtection` refuses a form posted from another site. Logs hold the path and Core's error, no amounts.
- C61 `make run` gives the Ledger and Core free ports, the console `CONSOLE_ADDR` or `127.0.0.1:8082`, and creates a tenant per run. It prints Core's address and the tenant too. Not in CI.
- C62 A caller's name is the common name of its certificate; an operation is the last element of the request path, the method name. The allow-list is `caller=Operation,Operation;caller=*`. TLS 1.3 only. A request without a verified certificate is `unauthenticated`, a caller or operation off the list is `permission_denied`; a connection without a certificate of the CA fails in the handshake, which a Connect client reports as `unavailable`. The tenant header of an allowed caller is trusted, as before: Core is the caller and names the tenant.
- C63 `ledger/app.New`: TLS needs an allow-list (an empty one would refuse everyone), an allow-list needs TLS, and an address that is not loopback needs TLS. This replaces the rule of C38.
- C64 Configuration. `ledger serve`: `-tls-ca`, `-tls-cert`, `-tls-key`, `-allow` (`LEDGER_TLS_CA`, `LEDGER_TLS_CERT`, `LEDGER_TLS_KEY`, `LEDGER_ALLOW`), and `LEDGER_MONITOR_DSN` from the environment only. `core serve` and `core admin bootstrap-tenant`: `-ledger-tls-ca`, `-ledger-tls-cert`, `-ledger-tls-key` (`CORE_LEDGER_TLS_*`), with an `https` Ledger URL. The three files are given together or not at all.
- C65 Errors of the Ledger: one that `inTx` does not map is logged with its text and answered as `internal` with the text `internal error`, the form of C48. The mapped unique and foreign key violations still name the constraint.
- C66 The monitor has a pool of its own when `MonitorDSN` is set and reads the tenant list there too. Nothing waits for a replica to catch up: the checks are of one snapshot, so a lagging replica is consistent, only late.
- C67 A span is named after the procedure (`cbs.ledger.v1.LedgerService/PostTransaction`), of kind client or server; a failed call has status error with the Connect code as its description. A client injects `traceparent`, so with tracing on the Ledger stores the trace of Core's call in `transactions.traceparent`. Without a tracer provider nothing is injected.
- C68 `devstack` and `e2e` grant Core's certificate exactly `core/app.LedgerOperations` (seven operations); the tests' own client to the Ledger is the caller `test` with `*`. `ledger-demo`, `TestRun` and the Ledger's API tests stay plain on loopback, so both forms of the listener run in CI.
- C69 Core's callers present the issuer's ID token as a bearer token, made out to the console's client id. Dex's access tokens are not meant to be read by a third party. Core checks signature, issuer, audience and expiry on every request, then reads `staff_roles`.
- C70 Roles: a maker may call every operation; a checker the three queries, until chunk 5 gives it approvals. An operation that is not in the table is refused to everyone. No accepted token: `unauthenticated`, with the reason in Core's log only. No row in `staff_roles`, or a role that may not call the operation: `permission_denied`.
- C71 `staff_roles` has one row per subject: one tenant, one role. No row-level security (it is read to find the tenant); `core_app` can only read it; `core admin set-staff-role` writes it as the owner and replaces what the subject had. There is no command to remove a subject. A change takes effect with the next request.
- C72 The actor is the token's subject, an opaque string of the issuer (for Dex, its encoding of user id and connector). The e-mail address is shown by the console and stored nowhere.
- C73 `read_audit` gets one row per query that found the account: subject, operation, account, time. It is written in the transaction of the lookup, before the Ledger is asked, so a read that then fails is recorded too. A query that finds nothing, and a refused caller, leave no row.
- C74 The console's session is the ID token in a cookie (`HttpOnly`, `SameSite=Lax`), checked on every request and valid as long as the token (24 hours from Dex); there is no refresh. Signing out drops the cookie and does not sign out at the issuer. State and nonce of a sign-in are in a cookie for 10 minutes. A request sent by htmx that needs a sign-in is answered with `HX-Redirect`, because htmx cannot follow a redirect to another site.
- C75 Configuration. `core serve`: `-oidc-issuer`, `-oidc-audience` (`CORE_OIDC_ISSUER`, `CORE_OIDC_AUDIENCE`), both required. `console`: `-oidc-issuer`, `-oidc-client-id` (default `console`), `-url` (the address the issuer sends the browser back to), `CONSOLE_OIDC_CLIENT_SECRET` from the environment only; `-tenant` is gone. Both read the issuer's discovery document at start and do not start without it.
- C76 Dex for dev and CI: `ghcr.io/dexidp/dex:v2.41.1` on `127.0.0.1:5556`, storage in memory (a restart ends every session), the password grant enabled for tests and demos, four users with the password `password`. `demo@example.com` is the maker of `make demo-core`, so a demo does not take maker and checker from a running `make run`. A second client, `not-console`, exists for the test of the audience.

## B1 results

2026-12-03, Apple M2, Postgres 18 in Docker Desktop with default settings, `make bench` (3 s per case, without the race detector). One run; not a capacity figure.

| Case | Transactions per second | Per transaction |
| --- | --- | --- |
| one writer | 331 | 3.0 ms |
| 16 writers, own accounts, one calendar | 1102 | 0.91 ms |
| 16 writers, own accounts, own calendars | 1053 | 0.95 ms |
| 16 writers, one unchecked internal account | 451 | 2.2 ms |

The shared calendar lock has no cost that this run can measure: one calendar was not slower than 16. Writers on one internal account queue for its balance row and reach 1.4 times the rate of a single writer.

## Schema questions

Settled in chunk 2, in migration 00001:

- S1 `transactions.hash_version smallint NOT NULL` records the canonical form of `metadata_hash` and `header_hash`.
- S2 The month is derived from the UUIDv7. `posting.Post` builds the id from `booked_at` (`id.NewAt`), and `transactions` has `CHECK (uuid_extract_timestamp(transaction_id) = date_trunc('milliseconds', booked_at))`. A lookup by id adds `booked_at >= t AND booked_at < t + 1 ms` with `t = id.Time()`. No reference needs a `booked_at` column. Checked with `EXPLAIN ANALYZE`: 12 of 13 partitions removed, for `transactions` and `postings`.

Open:

- S3 No foreign key from `postings` to `transactions`. Can be added later.
- S4 A role with `REPLICATION` can decode the whole database with another output plugin; grants do not bound `ledger_relay`. Affects the plan's claim that the relay "cannot read anything else".
- S5 Creating a partition takes `ACCESS EXCLUSIVE` on the parent for an instant. Relevant to `maintain` under load (step 10).
- S6 `id.Parse` accepts upper-case hex. Harmless so far: hashes take the 16 bytes of an id, never its text.

## Plan proposals implemented without review

- R1 Hash chain canonical form version 1 (Q2), in `ledger/internal/chain/chain.go`. As the plan states it, with these details added: a field is a 4-byte big-endian length and the bytes; ids are their 16 bytes; `seq` and the hash version are 8-byte big-endian integers; `booked_at` is microseconds since the epoch as an 8-byte integer; dates are `YYYY-MM-DD`; an absent optional field (reverses, hold, correlation id) has length 0. The first field of every hash is a tag naming its kind (`cbs.ledger.field`, `.metadata`, `.header`, `.posting`, `.root`, `.request`). `field_hash` covers the tag, the 16-byte salt and the value. The header hash covers `causation_id` after `correlation_id`. Things a reviewer may want changed: `balance_after` and `traceparent` are not hashed; the header hash has no version field of its own (the posting hash starts with the version and covers the header hash). `TestGolden` freezes the output.
- R2 `READ COMMITTED` with row locks: advisory lock per idempotency key, calendars `FOR SHARE` by calendar id, balances `FOR UPDATE` by account id. The race tests pass; removing the `FOR UPDATE` or the advisory lock makes them fail.

- R2, changed in chunk 4: the calendar lock is an advisory lock (D13).
- R2, extended in chunk 3: an advisory transaction lock per original for reversals, taken after the one for the idempotency key and before the calendars. Removing it, or the lookup behind it, fails `TestReversal`.
- R3 Hold rules, as the plan states them: `authorisation` counts in `pending_debit`, the other kinds in `reserved`; only an `authorisation` may carry `expires_at`; `block_debits` rejects new holds, raises and captures (a capture on a blocked account is rejected with `debits_blocked`; Q11 stays open); `ReleaseHold` is always allowed; `CloseAccount` needs zero in `booked`, `pending_debit` and `reserved` and no open hold.

## Known gaps

- G2 With no tenant set, a read of an empty table returns no rows instead of an error, because the policy is evaluated per row. Inserts always fail.
- G3 `make test-prop` runs `-run '^TestProp'`: the rapid state machine only. P4, P5 and P7 are plain tests and run with `make test`.
- G4 Ids are not monotonic within one millisecond.
- G5 Old template databases (`tmpl_*`) accumulate until `make down`.
- G6 Concurrent `ledger maintain` runs are untested.
- G9 Without TLS there is no authentication beyond the trusted header, and `ledger serve` listens on loopback only. With TLS (step 2, chunk 3) callers are authenticated by certificate (C62, C63).
- G10 Closed in step 2, chunk 3 (C65). Before, an error that was not mapped returned the database error text.
- G11 A balance beyond 38 digits fails the transaction with a database error instead of a rejection.
- G12 `GetBalances` and the response of `PostTransaction` carry no asset or entity; the caller knows them.
- G13 A rapid failure writes a reproduction file under `ledger/internal/api/testdata/rapid/`. Not ignored by git.

- G14 The holds of a suspended tenant do not expire until it is active again.
- G15 Two expiry workers at once, and a `Router` with a dedicated database, are untested.
- G16 The state machine logs how often each command was accepted and each rejection reason was reached (`go test -v -run TestProp`), but asserts none of it. In a run of 100 every reason was reached; the rarest were `ReverseTransaction insufficient_funds` (1 to 5), `CloseAccount holds_open` (3 to 7) and sweep raises (4 to 14). About 45% of postings, 20% of captures and 55% of new holds were accepted.
- G17 `TestConstraintRacesDebit` delays the constraint by 0 to 0.7 ms so that both orders happen (about half each on the development machine). On a much slower or faster machine one order may dominate; the test logs the split.
- G18 `rank` is stored and returned, nothing orders by it. `hold_events` has no query in the API.
- G20 Personal fields can be written and redacted but not read: no query returns them, and the relay that decrypts them is step 3.
- G21 No re-encryption after a key rotation; old key ids must stay in the `KeyProvider`.
- G22 `VerifyChain` reads a whole account in one request. An account with millions of postings needs a range or a job.
- G23 The first-read check of P3 runs in the state machine only, and `chain_roots` has no rows there.
- G24 The calendar lock of the hold commands has no test of its own: holds carry no business date, so nothing observable depends on it.
- G25 Calendar lock keys are a 64-bit hash of tenant and calendar. A collision makes two calendars share a lock, which costs waiting and nothing else.

- G26 The CI workflow has not run. `actions/checkout@v4` and `actions/setup-go@v5` with Go 1.27.4 from `go.mod`, Docker Compose on the runner, and the `buf breaking` step are untested there.
- G27 Two `ledger serve` processes on one database both cut roots and run the monitor. Untested, and nothing elects one.
- G28 Each `make demo-ledger` leaves a tenant in `cbs_ledger`, with `chain_roots` rows whose files were in a temporary directory. `make down` clears it.
- G29 `ledger serve` has no health endpoint; the demo waits for the port. The demo picks a free port and hands it to the Ledger, which another process could take in between.
- G30 `serve` itself (flags, environment, signals) is run by the demo only; no Go test starts it. `app` and `parseFieldKeys` are tested.
- G31 The monitor's window is a fixed hour. If no pass runs for longer, transactions booked in the gap are never checked by `Balanced`; the balances are.
- G32 `README.md` still says no code exists.

- G33 An intent whose Ledger call fails for good (a Connect error that a retry cannot cure) stays pending and is retried on every recovery pass, forever. Giving up and the stuck-intent queue are chunk 6.
- G34 `OpenAccount` at the Ledger has no rejection, so a delisted asset is such a permanent failure (G33), and the account stays `opening`.
- G35 `account_not_active` cannot be reached yet: no command leaves an account in another status that `accounts.Get` finds.
- G36 Two Core processes both run the recovery ticker. Harmless (the Ledger and the command log deduplicate), untested.
- G37 `BootstrapTenant` repeated on a later day fails at the Ledger, which refuses the fixed calendar key with another date.
- G38 A Postgres volume created before Core existed has no Core roles: `compose/initdb` runs once. `make down && make up` recreates it; or run `compose/initdb/02-core.sql` as the superuser.
- G39 Dev databases filled before the hash form changed hold transactions that no longer verify; `ledger serve` logs them as violations on every monitor pass. `make down` clears them.
- G40 `core serve` and the demo are run by `make demo-core` only; no Go test starts the binary.
- G41 Core's queries do not check that the tenant is active; row-level security returns nothing for an unknown one (as C16).

- G42 Every `make run` creates a tenant, so accounts of an earlier run cannot be found from the console. `console -tenant` against services started by hand reaches them.
- G43 The account page shows the newest 100 postings; there is no link to older ones.
- G44 If Core answers neither the command nor the page load after it, the console shows the start page and the form's key is gone. The command is then completed by Core's recovery, not by sending the form again.
- G45 No test starts the `console` binary or `make run`, and the tests speak plain HTTP: htmx's part (boosted forms, the redirect after opening, the actor selector on change) was checked by hand in a browser on 2026-12-03, as was a clean stop on an interrupt.
- G46 Closed in chunk 4: staff sign in, and Core audits the reads.
- G47 The product code and the two type codes are constants of the console; Core has no query for products or posting rules.
- G48 The loopback check exists three times (`ledger/app`, `core/app`, `console/app`). Chunk 3 changes the rule for the services.

- G49 Certificates and the CA are read once at start: rotating one needs a restart. A dev certificate is valid for a day, so a `make run` left up longer loses the Ledger.
- G50 `devstack` waits for a service by opening a TCP connection and closing it, which a Ledger with TLS logs as a handshake error, once per start.
- G51 `devstack` spells out Core's seven operations in `LEDGER_ALLOW`, because it may not import `core/app`. `make demo-core` fails if one is missing; one too many goes unnoticed.
- G52 A refused caller gets its answer and nothing else: no log line, no counter.
- G53 The console's calls have no span, so a trace starts at Core's handler. Background jobs (hold expiry, root cuts, monitor, intent recovery) have none either; a recovered intent's Ledger call starts a trace of its own.
- G54 The monitor on a real replica is untested: dev and CI have none. `TestMonitorDatabase` uses a second database that differs from the first.

- G55 The console's nonce check has no test: it needs an ID token with another nonce. A mutation that removes it does not compile, which proves nothing.
- G56 The console does not know the user's role, so a checker sees the forms and gets Core's refusal. Core has no query for who the caller is.
- G57 A token is good until it expires: there is no revocation, and Core's listener has no TLS (D35). Removing a subject from `staff_roles` needs SQL.
- G58 Refused calls are not in `read_audit` or `command_log`; a refused token leaves a log line, a refused role nothing.
- G59 `make run` moves maker and checker to its new tenant (C71, G42); the accounts of the run before are out of their reach.
- G60 Pulling the Dex image in CI is untested, like the rest of the workflow (G26).
- G61 In a browser only the maker's path was checked by hand; checker, outsider and sign-out are covered by `TestConsole`, which speaks plain HTTP.

## Tool facts

- Checked: `sqlc` under `go tool` builds and generates with `CGO_ENABLED=0`.
- Checked: logical decoding ignores row-level security. `ledger_relay` decoded an insert on `ledger_events` while its `SELECT` on the table failed for lack of a tenant. The initial table copy is a `SELECT` and would hit the policy.
- Checked: an inactive logical replication slot does not block `DROP DATABASE`. An active one was not tested.
- Open: whether `COPY FROM` works on a table with row-level security. Not tried; postings are inserted one statement each.
- Checked: pgx encodes `[]id.ID` as `uuid[]` and scans a `NULL` `text[]` to a nil slice and `'{}'` to an empty one, which the allow-list relies on.
- Checked: `uuid_extract_timestamp` (PostgreSQL 17 and later) is accepted in a CHECK on a partitioned table.
- Checked: jsonb and text reject U+0000. Found by the state machine.
- Checked: rapid's `IntRange` favours the bounds, so `IntRange(1, n) == 1` is far more frequent than 1 in n. The generator weights with `SampledFrom` over repeated values.
- Checked: rapid's `Repeat` draws the action names with equal weight; an action listed under several names is drawn that much more often. The average run is 30 actions; `flag.Set("rapid.steps", ...)` in `TestMain` changes the default and a flag on the command line still wins. The Ledger's API tests set 50.
- Checked: `FOR UPDATE SKIP LOCKED` on `open_holds` and a second `pg_advisory_xact_lock` in one transaction work as `ledger_app` under row-level security.
- Checked: sqlc generates `:exec` for a `SELECT ... FOR SHARE` that is run for its lock only.
- Changed: `pgregory.net/rapid` went from v1.2.0 (indirect) to v1.3.0 when it became a direct dependency.
- Checked: a row's `FOR SHARE` is granted while a `FOR UPDATE` on it waits; advisory locks queue in order (D13).
- Checked: `to_regclass` works as `ledger_app`, and `sqlc.embed` on a join of two partitioned tables.
- Checked: `ledger_relay` opens a logical replication connection (`replication=database`) and creates a temporary slot under the image's `pg_hba.conf`. With `publish_via_partition_root` the relation messages carry the parent's name; without it P9 fails.
- Checked: `http.Server.Protocols` with `SetUnencryptedHTTP2` serves a Connect client in gRPC mode; without it that client fails.
- Checked: the OTLP metric exporter sends a request at shutdown even when nothing was recorded, so a test of the export has to read the body.
- Checked: `depguard` in golangci-lint v2 takes negated `files` patterns (`!**/ledger/cmd/**`).
- Checked: `go tool govulncheck ./...` reported no vulnerabilities on 2026-12-03.
- Changed: new direct dependencies `github.com/jackc/pglogrepl` (tests only) and `go.opentelemetry.io/otel` with `sdk`, `sdk/metric`, `otlptracehttp`, `otlpmetrichttp` at v1.47.0; tool `golang.org/x/vuln/cmd/govulncheck`. `go get` raised `golang.org/x/net`, `x/term`, `x/tools` and `x/telemetry`.
- Open: River's migration SQL export, and whether its scheduling follows the injected clock.
- Checked: sqlc generates one package per `sql` entry from a shared schema directory; with `omit_unused_structs` each package has only the models its queries use.
- Checked: with forced row-level security and no tenant set, `UPDATE` and `DELETE` fail on the policy's `current_setting` before the permission check. A grant test has to set a tenant.
- Checked: `depguard` knows `$test` in `files`, and a method expression on a generated Connect client interface (`LedgerServiceClient.OpenAccount`) works as a function value.
- Changed: tool `github.com/a-h/templ/cmd/templ` v0.3.1118 and its runtime package as a direct dependency; `go get` raised `github.com/fsnotify/fsnotify` to v1.10.1. htmx 2.0.4 from unpkg, SHA-256 `e209dda5c8235479f3166defc7750e1dbcd5a5c1808b7792fc2e6733768fb447`.
- Checked: after a boosted form whose answer is a 303, htmx 2 puts the redirect's target in the address bar. `http.CrossOriginProtection` passes a request without `Sec-Fetch-Site` and `Origin`, which is how the tests post.
- Checked: `http.Server` with `Protocols.SetHTTP2`, a `TLSConfig` and `ServeTLS(listener, "", "")` serves a Connect client in gRPC mode over TLS. A TLS 1.3 client without a certificate completes its side of the handshake and fails on the first request.
- Checked: a tracer taken from `otel.Tracer` before `SetTracerProvider` records once the provider is set (`TestTrace` sets it before the services start; the interceptor takes its tracer when the handler is built).
- Changed: new direct dependencies `github.com/coreos/go-oidc/v3` v3.21.0 and `golang.org/x/oauth2` v0.38.0 (raised from v0.36.0, indirect).
- Checked: Dex's `sub` for a static user is stable across restarts (`CglkZXYtbWFrZXISBWxvY2Fs` for user id `dev-maker`), and the password grant returns an ID token for a confidential static client when `oauth2.passwordConnector` is `local`.
- Checked: the last character of an RS256 signature in base64url carries four padding bits, so changing it can leave the signature as it was. A test that forges a signature changes a character further in.
- Checked: a request sent by htmx cannot be redirected to the issuer (another origin); `HX-Redirect` with status 204 makes htmx load the page instead.

## Local setup

- Postgres 18 from `make up` on `localhost:54329`, superuser `postgres` / `postgres`. Role passwords equal the role names. Dev only.
- `CBS_TEST_ADMIN_DSN` points the tests at another server.
- `make demo-ledger` uses the database `cbs_ledger` from `compose/initdb`; `LEDGER_OWNER_DSN` and `LEDGER_APP_DSN` override its connection strings. `make bench` runs B1. `ledger` without arguments prints the configuration of `serve`.
- `newEnv(t)` in `ledger/internal/api/harness_test.go` serves the handler on a test server over such a database; `seed` gives a tenant with a calendar, an entity and an asset. The fixture has `constrain`, `limit`, `hold`, `wantBalance`, `wantEvents` and `wantPostings`; `holds_test.go` adds `capture`, `adjust` and `release`; `integrity_test.go` adds `closeDay`, `defineField`, `history` (postings in two months with metadata, a capture and a reversal) and `asOwner` (damage and repair a row). `newEnv` serves with `testKeys`; `newEnvWith(t, nil)` is a service without field encryption.
- `ledgertest.New(t)` gives a migrated database per test with pools for the owner, app and redaction roles and a test clock at 2026-01-15. Partitions exist from January 2026 to January 2027.
- `make demo-core` uses `cbs_ledger` and `cbs_core`; `CORE_OWNER_DSN` and `CORE_APP_DSN` override Core's connection strings. `core` without arguments prints the configuration of `serve`.
- `newEnv(t)` in `e2e/e2e_test.go` starts a Ledger and a Core on fresh databases with one bootstrapped tenant, at the test clock of `ledgertest`, with mutual TLS between them from a CA made for the test. `e.link.fault` loses the request or the response of Core's Ledger calls; `e.recover(n)` runs one recovery pass and expects n completions; `e.ledger` is a client straight to the Ledger. `coretest.New(t)` gives a migrated Core database.
- `make run` starts Ledger, Core and the console (http://127.0.0.1:8082, or `CONSOLE_ADDR`) with a new tenant; Ctrl-C stops them. `newConsole(t)` in `e2e/console_test.go` is `newEnv` plus a console and an HTTP client with a cookie jar; `c.send` returns status, final path and page.
- `make up` also starts Dex on `127.0.0.1:5556`; `make test` needs it. Users: `maker@example.com`, `checker@example.com`, `outsider@example.com` (no role), `demo@example.com`, all with the password `password`. `make run` asks for a sign-in.
- In `e2e`: `signIn(t, email)` is a user's token and subject, `e.c` is Core's client as the maker, `e.as(email)` as another user, `e.setRole` and `e.newTenant` change who is staff of what, `query[T](e, sql)` reads Core's database in the tenant. `newConsole(t)` is signed in as the maker; `c.signIn` and `c.signOut` change the user.
