# CBS implementation plan

Source of truth for the design: `book/manuscript/01-overview.md` to `11-roadmap.md`. This plan turns the build order in chapter 11 into milestones. Chapter references are written as (ch. N).

This file holds the decisions, the rules for the repository and the databases, and the work still to do. What is built is deleted from it; `docs/status.md` says what is built and records the decisions made during the build. Steps 1 and 2 are built, step 3 in part.

## 1. Decisions

### 1.1 Tools

| # | Concern | Decision | Why |
| --- | --- | --- | --- |
| T1 | Language, database | Go, PostgreSQL | Given |
| T2 | SQL access | `pgx` v5 + `sqlc` | pgx is needed for numeric amounts, COPY and logical replication. sqlc generates typed Go from hand-written SQL, so statement shape and locking stay visible |
| T3 | Schema migrations | `goose`, plain SQL files, embedded with `embed.FS` | Per-file no-transaction flag for online index builds; fits expand, migrate, contract (ch. 9) |
| T4 | API contract and transport | Protobuf + `buf` + ConnectRPC | One IDL for commands, queries and events. Connect handlers run on `net/http` and serve gRPC and HTTP/JSON from the same code |
| T5 | Event schema registry | Schemas in the repo under `api/proto`, `buf breaking` in CI. No registry server | Git is the registry. Covers R4. A runtime registry is added when third-party producers exist |
| T6 | Broker | Kafka protocol. Redpanda in dev and CI, `franz-go` client. Production broker vendor open | Partition by account id, long retention, ACLs per topic. Pure-Go client |
| T7 | WAL relay | Own Go relay on `jackc/pglogrepl` over Postgres logical replication (`pgoutput`, publications, slots) | The mapping from ledger rows to public events and the derived `balance.changed` are custom logic. No JVM |
| T8 | Property tests | `pgregory.net/rapid` | State-machine tests with shrinking |
| T9 | Test database | One Postgres from Docker Compose, in CI too; a test helper creates a database per test from a migrated template | No library |
| T10 | Telemetry | OpenTelemetry Go SDK, OTLP export. `grafana/otel-lgtm` container in dev (not in `compose.yaml` yet). Logs through `log/slog`. Production backend open | Code depends on OTLP only |
| T11 | CI and static checks | GitHub Actions; `go vet`, `golangci-lint` (with `depguard`), `go test -race`, `buf lint`, `buf breaking`, `sqlc diff`, `govulncheck` | The repo is `github.com/raphi011/cbs` |
| T12 | Containers | Multi-stage Dockerfile per binary (distroless static), Docker Compose for dev and CI. Orchestrator decided at step 10. No Dockerfile yet: the services run as processes | Cloud vendor is out of the book's scope |
| T13 | Console UI | `templ` + `htmx`, server-rendered by a Go binary | No Node toolchain. htmx is one vendored file |
| T14 | AuthN | `coreos/go-oidc` + `golang.org/x/oauth2`; Dex as IdP in dev and CI. Service-to-service mTLS with `crypto/tls` | Real identities for maker-checker from step 2 |
| T15 | Job queue | River (Go + Postgres) | Transactional enqueue with Core state, retries, unique jobs |
| T16 | Reference warehouse | A separate Postgres database plus a Go consumer | Proves the event contract and the daily control with no new tool |
| T17 | Task runner, tool pinning | `Makefile`; CLI tools pinned with the `tool` directive in `go.mod` and run as `go tool <name>` | Nothing to install besides Go and Docker |

No extra tool needed, standard library or Postgres feature used instead:

- Amounts: `numeric(38,0)` in Postgres, `math/big.Int` in Go, integer strings in the smallest unit in APIs. No decimal library.
- Ids: UUIDv7 built in `platform/id` from the `Clock` and `crypto/rand`. No uuid library.
- Hash chain: `crypto/sha256`. Signatures: `crypto/ed25519` behind a `Signer` interface until a KMS is chosen.
- Field encryption: `crypto/aes` GCM behind a `KeyProvider` interface.
- Tenant isolation: Postgres row-level security. Append-only: Postgres grants.
- Partitioning: declarative range partitions, created ahead by each service's `maintain`. No extension.
- Authorisation: role and attribute checks written in Go. No policy engine.
- Config: `flag` and environment variables. Assertions: `testing`. HTTP routing: `net/http`.
- Hold expiry in the Ledger: a goroutine claiming rows with `FOR UPDATE SKIP LOCKED`. River is used in Core and Gateway only.

### 1.2 Design decisions

| # | Decision | Effect on the build |
| --- | --- | --- |
| D1 | PostgreSQL | Settled before this plan |
| D2 | Shared tables, `tenant_id` first in every key, row-level security, tenant-to-database routing | One migration run per database. A tenant can be moved to a dedicated database without a code change |
| D11 | Legal entity from step 1 | `entity_id` on ledger accounts, postings and events. Balancing is per transaction, entity and asset |
| D14 | One ledger account per loan component | Core models one contract with N ledger accounts from step 2. The same model serves multi-currency containers |
| D5, D13 | Multi-tenant product, run as a service | One Go module, three service binaries, one version. Tenant operations (quotas, rings, offboarding) are in scope at step 10 |

Still open: D3, D4, D8, D9, D10, D12, D15. See section 5.

### 1.3 Several legal entities in one tenant

A banking group with several licences (a French and a German bank) may run as one tenant. The Ledger needs no change: it has entities, and balances per transaction, entity and asset. The work is in Core, the Gateway and the console, in the chunks M2 to M6 under steps 4, 7 and 10; M1, the entity registry, is built. Decided with the user:

| # | Decision | Effect on the build |
| --- | --- | --- |
| E1 | Staff access per entity is checked by Core, not by row-level security | A subject has a set of entities. Core checks the account's entity on every command, query and approval. The database separates tenants only |
| E2 | A party is one id per tenant; its verification status is per entity | `parties` is keyed by party and entity. `SetPartyStatus` names the entity and activates that entity's pending accounts only. One check for the whole group is the caller setting each entity |
| E3 | A transfer across entities is one Ledger transaction | Four postings: each entity balances through its intercompany account with the other. Settling the intercompany balance is a separate treasury transaction |
| E4 | One calendar and one business date per asset, shared by the entities | No Ledger change. Holidays that differ per country go on the product's calendar and move value dates and fees only |
| E5 | A product belongs to one entity | `products.entity_id`; the code is unique per tenant and entity. Posting rules are per tenant, internal accounts per entity |
| E6 | `entity_id` on the event envelope; topics stay per tenant | A Gateway credential and a webhook endpoint may be limited to entities, and the Gateway filters. Both sides see a cross-entity transaction in full |
| E7 | A branch is an attribute of Core's account | A registry per entity and a nullable branch on the account, with history. It is on account events and a column of the GL feed. The Ledger does not know it. A branch that is its own book is an entity |
| E8 | Intercompany accounts are a pair per ordered entity pair and asset | `ic_receivable` and `ic_payable`, each naming its counterparty, so the daily reconciliation compares mirror pairs as ch. 8 asks |

Per tenant: assets, calendars and cut-offs, posting rules and type codes, party ids, topics, the idempotency window. Per entity: internal accounts, number range, products and with them fees and limits, party status, period lock, GL feed and functional currency, staff scope, branches.

Two tenants, not one, when any of these holds:

- Staff or systems of one bank must be unable to read the other's customer data, and a check in Core is not accepted as the control (E1 is not database-enforced, and E6 shows a cross-entity transaction to both sides).
- The banks need different business dates or cut-offs for the same asset (E4).
- Data of one bank must stay in a country, a database or under an encryption key of its own. Field keys, the hash chain, backups and the replication slot are per tenant or per database.
- One bank must be separable on its own: resolution planning, a sale, an exit from the outsourcing. Offboarding export, release rings and quotas (step 10) are per tenant.
- The banks need different retention or erasure rules, or different software versions.

Two tenants share nothing: no shared party, no intercompany accounts, and a transfer between them is a payment over a rail. Splitting one tenant into two later is a migration through the command API (step 10), not a setting.

## 2. Repository layout

One Go module. Each service keeps its code under its own `internal/`, so the Go compiler stops one service importing another's packages. The Ledger, Core and the console each export one package, `app`, that wires them up; the simulator needs it to run Core and Ledger in one process. The Gateway has none: its binary calls its packages. `depguard` adds the rules the compiler cannot express: `app` is imported only by that service's `cmd`, by `e2e/` and by `sim/`; a module's `store` package is imported only by that module; the test-database packages are imported by tests only; `platform` imports no service; the Gateway and the console import no service.

```
api/
  proto/cbs/ledger/v1/        Ledger commands and queries (internal contract, Core is the only caller)
  proto/cbs/core/v1/          Core's command and query API
  proto/cbs/events/v1/        event envelope and payloads
  proto/cbs/gateway/v1/       the public edge
  proto/cbs/ports/v1/         provider ports and hook contracts (steps 3, 7, 8; not built)
  gen/                        generated Go, committed; CI fails on diff
  events/                     catalogue names of the payloads, shared by Core's outbox and the relay
platform/                     shared, no business logic: money, clock, id, tenant, testdb, telemetry,
                              fieldcrypt, mtls, signing
ledger/
  cmd/ledger/                 binary; subcommands serve, maintain, admin
  cmd/ledger-demo/            make demo-ledger
  app/                        exported wiring; imported by cmd, e2e and sim only
  db/migrations/  db/queries/ goose SQL, sqlc SQL
  ledgertest/                 a migrated database per test
  internal/                   api, posting, holds, accounts, chain, dayclose, monitor, store (sqlc output),
                              model (in-memory model ledger, the tests' oracle)
core/
  cmd/core/  cmd/core-demo/  app/  db/  coretest/     as in ledger
  internal/                   one module per group of tables, each with its own sqlc store:
                              accounts, approvals, assets, authz, calendar, commandlog, entities, fees,
                              identifiers, intents, outbox, parties, postingrules, products, readaudit,
                              tenants; plus api, ledgerclient, scheduler, products/currentaccount.
                              To come: suspense, hooks (step 3); glfeed (step 4); interest, tax (step 5);
                              blocks (step 6)
gateway/
  cmd/gateway/                binary; subcommands relay, webhooks, edge, maintain, admin
  db/  gatewaytest/
  internal/                   relay, webhooks, edge. To come: identcache, hookhost, adapters/simrail (step 3)
console/
  cmd/console/  app/          back-office console; a client of Core's API, no database
  cmd/console-dev/            make run
e2e/                          tests over real services; may import the app packages
devstack/                     starts the services as processes for make run and the demos
compose/                      what compose.yaml mounts: initdb (roles, databases), Dex, Redpanda Console
warehouse/                    reference warehouse (step 4; not built)
sim/                          deterministic simulator (step 5; not built)
```

Deployables: `ledger`, `core`, `gateway`. `console` and `warehouse` are clients of the public contracts and hold no core state.

## 3. Database approach

- One database per service: `cbs_ledger`, `cbs_core`, `cbs_gateway`, plus `cbs_warehouse` (step 4). No foreign keys, views or queries across them.
- Up to four roles per database, created by `compose/initdb`. `<svc>_owner` runs migrations and partition maintenance. `<svc>_app` runs the service: `INSERT` and `SELECT` on append-only tables, no `UPDATE`, `DELETE` or `TRUNCATE` there. `<svc>_relay` has `REPLICATION` and `SELECT` on the published tables only (the Ledger and Core have one). `<svc>_redaction` may delete from the personal-data table and nothing else; only the Ledger has one so far.
- Every table starts with `tenant_id uuid`, and every primary key and index leads with it. Exempt: the tenant list, the tables that are read to find the tenant (`staff_roles`, `credentials`), and the bookkeeping tables of goose and River. Row-level security is enabled and forced on every other table with the policy `tenant_id = current_setting('cbs.tenant_id')::uuid`. `platform/tenant` opens every transaction with `set_config('cbs.tenant_id', $1, true)`; the tenant comes from the caller's credential, never from the payload (ch. 6).
- `platform/tenant` resolves a pool per tenant from a routing table in configuration. It has one entry.
- Background jobs that span tenants (hold expiry, root cuts, the invariant monitor) loop over the tenant list and set the tenant per transaction. No role of a service bypasses row-level security; `cbs_viewer`, the read-only role of the dev database viewer, does.
- Isolation level: `READ COMMITTED`, with every read of mutable state under a lock, in a fixed order. In the Ledger: an advisory lock on the idempotency key, then one on the original of a reversal, then the calendars (advisory, shared for postings and holds, exclusive for `CloseDay`), then the `balances` rows `FOR UPDATE` by account id ascending; `accounts` and `open_holds` are read only after the balance lock. A posting therefore never commits with a business date that has already closed. In Core: the command's key, then the account, then an identifier, then the sequence of an event stream. The race tests are the check.
- Postings and transactions are range-partitioned by `booked_at` month, hold events by `occurred_at` month, Core's outbox by `occurred_at` day, from the first migration (R10). They only ever gain nullable columns (ch. 9).
- A missing partition fails every posting or event, so `maintain` creates them ahead (the Ledger's months: 6; the days of Core's outbox: 90), and the Ledger's monitor alerts when fewer than 2 future months exist.
- The Gateway's relay reads a publication declared in the owning service's migrations. The publication is that service's published interface; the relay role can `SELECT` nothing else, though its `REPLICATION` attribute reaches further (G107 in `docs/status.md`). This is the one place another service touches a database it does not own, and it is the path the book prescribes (ch. 5).
- River's tables live in `cbs_core` and `cbs_gateway`. Its schema is applied through goose, from River's own migration SQL, so there is one migration path per database.

## 4. Work to do

### Step 3. Event contract, identifier registry, gateway with a simulated rail

Chunks 1 to 5 and M1 are built (`docs/status.md`). Three chunks are left.

**Chunk 6. Suspense and the simulated rail.** A simulated rail adapter (`gateway/internal/adapters/simrail`) that resolves identifiers, posts or books to suspense, and runs hold, capture, settle and return. `core/internal/suspense` with `suspense_items`; `identcache` in the Gateway. The Gateway needs a credential at Core first. Tables: `cbs_core`: `suspense_items`; `cbs_gateway`: `simrail_payments`.

**Chunk 7. Pre-commit hooks.** The contract in `ports/v1`, a timeout and a fail-open or fail-closed policy per transaction type, the decision stored with the command, `screening.decision_recorded`, and a simulated screening hook (R2). Tables: `cbs_core`: `hook_policies`, `hook_decisions`.

**Chunk 8. "Done when".** The inbound payment to a signed webhook as a demo in CI; the synthetic-tenant check in Compose.

**Tests.** A rail file delivered twice posts once. Unknown and closed accounts go to suspense, and the suspense balance equals the open items. A stalled hook follows its fail policy, and a veto reaches no Ledger call. The rail simulator misbehaves on purpose: duplicates, late returns, reordered callbacks.

**Done when.** An inbound payment on the simulated rail resolves an account number, posts, and arrives on a webhook with a valid signature; the synthetic-tenant check (ch. 9) runs every minute in Compose.

### Step 4. Warehouse feed and daily control snapshot

**Scope.** Ledger: per-account day snapshots for accounts with activity, booking-date closing balance, control totals per asset and entity, signed control snapshot export. Core: `business_day.closed` with the totals; the daily GL feed per GL code, asset, entity and business date; the period lock date per entity with `accounting_period.closed` and `accounting_period.reopened`; the subledger trial balance from snapshots (gap 7). Reference warehouse: raw event table, balance views, daily comparison, break events and their repair queue in the console.

**Tables.** `cbs_ledger`: `account_day_snapshots`, `control_snapshots`. `cbs_core`: `reconciliation_breaks`, `gl_feed`, `period_locks`. `cbs_warehouse`: `raw_events`, views.

**Multi-entity chunks** (section 1.3). Before the feed, so the feed, the period lock and the control totals are tested with two entities.

- M2 Staff and parties per entity. `staff_entities (subject, entity_id)`; a subject without the account's entity is refused, and lists are filtered (E1). `approvals.entity_id`: the checker needs the entity too. Tenant-wide commands (`CreateEntity`, `AddAsset`, `SetCalendarDay`, queues without an account) need every entity of the tenant. `parties` keyed by party and entity (E2). Console: the entity on every account and approval, a filter.
- M3 Entity on events, branches. `Event.entity_id` (E6): the account's, the product's or empty for a tenant-wide event. `cbs_gateway`: `credentials.entities` and `webhook_endpoints.entities`, NULL for all; the Gateway drops what the endpoint may not see, and a transaction that posts to two entities goes to both. `cbs_core`: `branches (entity_id, code)`, `accounts.branch_code` with history, `account.branch_changed` (E7). The GL feed gains the branch column and names the entity's functional currency; amounts stay in the asset. The feed of an entity and date is complete when every calendar of an asset the entity has accounts in has closed.

**Tests.** Drop or duplicate an event on purpose: the next day's comparison reports a break. Replay from the broker rebuilds the warehouse to the same totals. The authorisation matrix of step 2 runs per entity: staff of one entity cannot read, enter or approve for the other. An endpoint limited to one entity receives nothing of the other. The feed and the control totals of two entities each balance on their own.

**Done when.** A day close in Compose produces a signed snapshot and a passing comparison, and an injected fault produces a break that is closed through the console. The day's feed has both entities.

### Step 5. Savings account with interest, clock, simulation

**Scope.** Second hand-written product. Value-date snapshots with re-versioning on back-valued postings, and `balance.value_dated_changed` with the earliest affected date. Daily accrual per account and date, unrounded. Aggregated ledger posting per product, asset and day. Capitalisation with flat-rate withholding in the same transaction. Recalculation with correction records (R3). The daily accrual control. Per-tenant clock in non-production. The simulator: Core and Ledger in one process, an in-process transport with injected faults, a seeded schedule.

**Packages.** `core/internal/interest`, `core/internal/products/savings`, `core/internal/tax` (provider port, flat-rate default), `sim/`.

**Tables.** `cbs_core`: `accrual_records` (append-only, published from the table on its own topic), `accrual_corrections`, `capitalisations`, `reference_rates`. `cbs_ledger`: value-date columns and versions on `account_day_snapshots`.

**Tests.** Golden files for accrual, reviewed by finance. A second, independent implementation in a test-only package using `math/big.Rat`. Clock run across month ends, leap days, holidays and daylight-saving changes. Metamorphic: postings applied in order and out of order end in the same balances and accruals. The simulator replays any failure from its seed.

**Done when.** Twelve months of accrual for a savings product run in seconds, and the sum of open accruals equals the interest payable balance on every simulated day.

### Step 6. Feature blocks and the product definition format

**Scope.** Extract the block interface (on open, before posting, after posting, on schedule, on close) from the two products. Blocks: interest, fees, limits including velocity counters, overdraft, dormancy with the unclaimed-funds transfer, statement cycle, and seizure with the protected-account reserve (`seizure.*` events, console screens, maker-checker). Product retirement and bulk migration as a resumable per-account job with a dry run. Product definitions as versioned, effective-dated documents; block parameters as Protobuf messages, so validation and the JSON form come from the existing IDL. Account overrides within bounds. Maker-checker and history on configuration. Block versions pinned per account. Statement period cut.

**Multi-entity.** A product definition names its entity (E5); fees, limits and the product calendar follow the product and so the entity. Limits across a party's accounts stop at the entity unless the definition says group. `CopyProduct` of M1 copies a definition.

**Tests.** Both products, re-expressed as definitions, pass their golden files unchanged. A new block version does not change a past or in-flight period.

**Done when.** A third product variant is created through the admin API without a deploy, simulated, approved and opened. D3 is then decided.

### Step 7. Second fiat asset and conversion

**Scope.** Multi-currency container. Asset delisting. Conversion as one transaction with four postings through position accounts. Rate provider port with a conformance kit. `conversion.executed`. Revaluation posting on command.

**Multi-entity chunks** (section 1.3). Here because the conversion needs the same thing: a posting rule with more than two postings (C53).

- M4 Transfers and intercompany legs. `posting_rule_legs` replaces the one internal account of a rule. `Transfer` between two customer accounts: two postings in one entity; across entities Core adds the intercompany legs (E3): debit the payer, credit `ic_payable` to B in A, debit `ic_receivable` from A in B, credit the payee. `internal_accounts.counterparty_entity_id` (E8); `CreateEntity` opens the pairs with every existing entity and asset, with a type-code allow-list at the Ledger. The maker needs the debited account's entity only; the payee is named by identifier. `INTERCOMPANY_SETTLEMENT` reduces both sides of a pair. A conversion across entities is not built: convert in one entity, then transfer.
- M5 Intercompany reconciliation. After the day close, per pair and asset: the receivable in A equals the payable in B, from the snapshots of step 4. A difference is a row in `reconciliation_breaks` and `intercompany.break_detected`, repaired through the console queue of step 4.

**Tests.** A cross-entity transfer asserts all four postings and that each entity and asset nets to zero; without the intercompany legs the Ledger answers `unbalanced`. Its reversal brings both pairs back. A direct posting to one side of a pair is refused by the allow-list; one forced in by adjustment is a break the next day.

**Done when.** A conversion posts atomically with rate and source recorded, both assets balance on their own, and a second rate provider passes the kit and replaces the first by configuration. A transfer from a customer of one entity to a customer of the other posts atomically, and the intercompany reconciliation passes and detects an injected difference.

### Step 8. First crypto asset through a custody port

**Scope.** `pending_credit`. Asset-network configuration. Deposit detected, then booked after N confirmations. Withdrawal as hold, broadcast, capture or release. Network fee in another asset. Custody-mirror accounts per asset, network and wallet. Custody reconciliation with break events. Deposit addresses in the identifier registry. Reorganisation as reversal. Custody port with a conformance kit and a misbehaving simulator.

**Done when.** A deposit and a withdrawal run on a test network, and the custody reconciliation passes and detects an injected mismatch.

### Step 9. Lending and term deposits

**Scope.** Component accounts per loan (D14). Versioned schedules. Allocation order as a product parameter. Back-valued repayment reruns allocation. Settlement quote and early repayment. Arrears and penalty interest. Rescheduling. Charge-off. Term deposits: debit restriction, maturity instruction, renewal, early withdrawal and penalty, notice accounts.

**Tests.** Schedule golden files per repayment type. Metamorphic allocation: on-time and back-valued repayments end in the same component balances. Component balances always sum to the contract's outstanding amount.

**Done when.** A loan runs from disbursement to settlement, and a term deposit to renewal, in the simulator across at least one year end.

### Step 10. Production readiness for the first tenant

**Scope.** Load and soak test on year-three data with accrual and day close running. Partition lifecycle, archive tier and executed retention. Hot-account aggregation if B1 and the load test require it. Restore and failover drills with verification. Threat model and external penetration test. Two migration rehearsals through the command API. Runbooks exercised. Tenant operations: quotas, release rings, sandbox, offboarding export. Mixed-version upgrade tests. Break-glass access with `access.break_glass_used`.

**Multi-entity.** M6: one migration rehearsal adds a second entity to a tenant with year-three data; the load test runs cross-entity transfers; the offboarding export can be cut per entity. One tenant or two (section 1.3) is recorded per group at onboarding, after the legal review of L1 to L8.

**Decided here, each with the user first:** orchestrator and deploy tooling, production broker, telemetry backend, KMS or HSM, write-once and archive storage, secrets manager, load-test tool.

**Done when.** The capacity targets in ch. 9 are measured, not proposed, and each drill has a retained evidence pack.

## 5. Open questions

To settle at the step named:

- Q3 (step 10) Hot accounts against the gapless sequence. Every account is synchronous today; `checked = false` skips only the balance check. B1 shows how soon the asynchronous aggregator is needed.
- Q4 (step 10) Pruning `commands`: the idempotency window, and how a late replay past it is recognised and rejected.
- Q7 (step 5) The simulator runs against a real Postgres, so `testing/synctest` cannot make it fully deterministic. Decide how much determinism is enough, or whether the simulator needs an in-memory store.
- Q8 (step 6) Expression language for rule expressions: a library or a small own evaluator.
- Q9 (step 8) Which test network and which custody simulator or sandbox.
- Q10 (step 10) Every vendor choice listed under step 10.
- Q11 (step 6) Whether a capture is allowed on an account with `block_debits`, for a seizure payout or a card settlement after a block.

Design gaps the book has not written yet: party-level limits across accounts, build versus buy.

Open decisions from the book: D3 (after step 6), D4, D8, D9, D10, D12, D15.

Several entities in one tenant (section 1.3) need legal confirmation before M2 and M4 are built:

- L1 Bank secrecy and data protection: may staff and systems of one group bank see the other's customer data at all, and is a check in Core (E1) an accepted control, or is separation by database required?
- L2 KYC reliance inside a group: may one bank rely on the other's identity check, and what must the relying bank hold itself (E2)?
- L3 A book transfer between two licensed banks without a payment system (E3): allowed, and how is it reported (payment statistics, cross-border reporting, payer information)?
- L4 Intercompany balances: large-exposure and intragroup limits, whether they may stay open overnight, and how they are settled.
- L5 One shared business date and cut-off for two banks (E4): accepted by both supervisors and both sets of customer terms?
- L6 Outsourcing and resolution: must each bank be able to leave or be separated on its own, with its own data export, keys and audit trail?
- L7 Data location and retention: per bank and country, and whether one database and one event topic for both is allowed (E6).
- L8 When local law makes a branch its own book (E7), and whether a foreign branch's number range comes from the host country.

Legal statements in the book (seizure rules, allocation order, unclaimed funds, outsourcing regimes) are from general knowledge and need review before the code that depends on them: steps 6 and 9 for product rules, step 10 for the rest.
