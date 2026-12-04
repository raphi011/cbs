# CBS implementation plan

Source of truth for the design: `book/manuscript/01-overview.md` to `11-roadmap.md`. This plan turns the build order in chapter 11 into milestones. Chapter references are written as (ch. N).

Status: see `docs/status.md` for what is built. Tool and design decisions below were confirmed by the user on 2026-12-03. Items marked **proposal** are this plan's own design detail and were not individually confirmed.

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
| T9 | Test database | One Postgres from Docker Compose (service container in CI); a test helper creates a database per test from a migrated template | No library |
| T10 | Telemetry | OpenTelemetry Go SDK, OTLP export. `grafana/otel-lgtm` container in dev. Logs through `log/slog`. Production backend open | Code depends on OTLP only |
| T11 | CI and static checks | GitHub Actions; `go vet`, `golangci-lint` (with `depguard`), `go test -race`, `buf lint`, `buf breaking`, `sqlc diff`, `govulncheck` | The repo is `github.com/raphi011/cbs` |
| T12 | Containers | Multi-stage Dockerfile per binary (distroless static), Docker Compose for dev and CI. Orchestrator decided at step 10 | Cloud vendor is out of the book's scope |
| T13 | Console UI | `templ` + `htmx`, server-rendered by a Go binary | No Node toolchain. htmx is one vendored file |
| T14 | AuthN | `coreos/go-oidc` + `golang.org/x/oauth2`; Dex as IdP in dev and CI. Service-to-service mTLS with `crypto/tls` | Real identities for maker-checker from step 2 |
| T15 | Job queue | River (Go + Postgres) | Transactional enqueue with Core state, retries, unique jobs |
| T16 | Reference warehouse | A separate Postgres database plus a Go consumer | Proves the event contract and the daily control with no new tool |
| T17 | Task runner, tool pinning | `Makefile`; CLI tools pinned with the `tool` directive in `go.mod` and run as `go tool <name>` | Nothing to install besides Go and Docker |

No extra tool needed, standard library or Postgres feature used instead:

- Amounts: `numeric(38,0)` in Postgres, `math/big.Int` in Go, decimal strings in APIs. No decimal library.
- Ids: UUIDv7 built in `platform/id` from the `Clock` and `crypto/rand`. No uuid library.
- Hash chain: `crypto/sha256`. Signatures: `crypto/ed25519` behind a `Signer` interface until a KMS is chosen.
- Field encryption: `crypto/aes` GCM behind a `KeyProvider` interface.
- Tenant isolation: Postgres row-level security. Append-only: Postgres grants.
- Partitioning: declarative range partitions; a Go job creates next month's partitions. No extension.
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

Still open and not blocking steps 1 to 3: D3, D4, D8, D9, D10, D12, D15. See section 6.

### 1.3 Several legal entities in one tenant

A banking group with several licences (a French and a German bank) may run as one tenant. The Ledger needs no change: it has entities, and balances per transaction, entity and asset since step 1. The work is in Core, the Gateway and the console, in the chunks M1 to M6 under steps 4, 6, 7 and 10. Decided with the user on 2026-12-04:

| # | Decision | Effect on the build |
| --- | --- | --- |
| E1 | Staff access per entity is checked by Core, not by row-level security | A subject has a set of entities. Core checks the account's entity on every command, query and approval. The database separates tenants only |
| E2 | A party is one id per tenant; its verification status is per entity | `parties` is keyed by party and entity. `SetPartyStatus` names the entity and activates that entity's pending accounts only. One check for the whole group is the caller setting each entity |
| E3 | A transfer across entities is one Ledger transaction | Four postings: each entity balances through its intercompany account with the other. Settling the intercompany balance is a separate treasury transaction |
| E4 | One calendar and one business date per asset, shared by the entities | No Ledger change. Holidays that differ per country go on the product's calendar and move value dates and fees only |
| E5 | A product belongs to one entity | `entity_id` moves from the version to the product; the code is unique per tenant and entity. Posting rules stay per tenant, internal accounts per entity |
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

One Go module. Each service keeps its code under its own `internal/`, so the Go compiler stops one service importing another's packages. Each service exports one package, `app`, that wires it up; the simulator needs it to run Core and Ledger in one process. `depguard` adds the rules the compiler cannot express: `app` is imported only by that service's `cmd` and by `sim/`, and inside Core a module's `store` package is imported only by that module.

```
go.mod                        module github.com/raphi011/cbs; tool directives
Makefile                      gen, lint, test, test-prop, up, down, demo-*
compose.yaml                  postgres (wal_level=logical); later redpanda, dex, otel-lgtm
buf.yaml  buf.gen.yaml
api/
  proto/cbs/ledger/v1/        Ledger commands and queries (internal contract, Core is the only caller)
  proto/cbs/core/v1/          public command and query API
  proto/cbs/events/v1/        event envelope and payloads (step 3)
  proto/cbs/ports/v1/         provider ports and hook contracts (steps 3, 7, 8)
  gen/                        generated Go, committed; CI fails on diff
platform/                     shared, no business logic
  money/                      Amount (big.Int + asset scale), pgx codec, string parsing
  clock/                      Clock interface; system and test implementations
  id/                         UUIDv7 from Clock and crypto/rand
  tenant/                     tenant in context; pool routing; tx helper that sets the RLS variable
  testdb/                     database-per-test helper
  telemetry/                  OTel and slog setup
  fieldcrypt/                 AES-GCM field encryption, KeyProvider interface
ledger/
  cmd/ledger/                 binary; subcommands serve, maintain, admin
  app/                        exported wiring: build the service from config; imported by cmd and sim only
  db/migrations/              goose SQL
  db/queries/                 sqlc SQL
  internal/
    api/                      Connect handlers, request validation
    posting/                  the posting transaction script, reversal
    holds/                    create, adjust, capture, release, expire
    accounts/  assets/        registry and constraints
    chain/                    canonical form, hashing, verification, signed roots
    dayclose/                 business date per calendar
    monitor/                  invariant checks, shared by tests and the production monitor
    store/                    sqlc output
    model/                    in-memory model ledger, used by tests as the oracle
core/
  cmd/core/
  app/                        exported wiring, as in ledger
  db/migrations/  db/queries/
  internal/                   accounts, products, intents, approvals, commandlog, readaudit,
                              calendar, postingrules, scheduler, outbox, authz, ledgerclient (step 2);
                              identifiers, suspense, hooks (step 3); glfeed (step 4);
                              interest, tax (step 5); blocks (step 6)
gateway/
  cmd/gateway/
  db/migrations/  db/queries/
  internal/                   relay, edge, webhooks, identcache, hookhost, adapters/simrail (step 3 on)
console/
  cmd/console/                back-office console; a client of the APIs, no database
warehouse/
  cmd/warehouse/              reference warehouse (step 4)
sim/                          deterministic simulator (step 5)
docs/
```

Deployables: `ledger`, `core`, `gateway`. `console` and `warehouse` are clients of the public contracts and hold no core state.

## 3. Database approach

- One database per service: `cbs_ledger`, `cbs_core`, `cbs_gateway`, plus `cbs_warehouse`. No foreign keys, views or queries across them.
- Four roles per database. `<svc>_owner` runs migrations and partition maintenance. `<svc>_app` runs the service: `INSERT` and `SELECT` on append-only tables, no `UPDATE`, `DELETE` or `TRUNCATE` there. `<svc>_relay` has `REPLICATION` and `SELECT` on the published tables only. `<svc>_redaction` may delete from the personal-data table and nothing else.
- Every table starts with `tenant_id uuid`, and every primary key and index leads with it. Exempt: the tenant list, and the bookkeeping tables of goose and River. Row-level security is enabled and forced on every other table with the policy `tenant_id = current_setting('cbs.tenant_id')::uuid`. `platform/tenant` opens every transaction with `set_config('cbs.tenant_id', $1, true)`; the tenant comes from the caller's credential, never from the payload (ch. 6).
- `platform/tenant` resolves a pool per tenant from a routing table in configuration. Step 1 has one entry.
- Background jobs that span tenants (hold expiry, root cuts, the invariant monitor) loop over the tenant list and set the tenant per transaction. No role bypasses row-level security.
- Isolation level: `READ COMMITTED`, with every read of mutable state under `SELECT ... FOR UPDATE` in a fixed lock order (account id ascending). **Proposal**; the race tests in step 1 are the check.
- Postings and transactions are range-partitioned by `booked_at` month, hold events by `occurred_at` month, from the first migration (R10). They only ever gain nullable columns (ch. 9).
- The Gateway's relay reads a publication declared in the owning service's migrations. The publication is that service's published interface; the relay role cannot read anything else. This is the one place another service touches a database it does not own, and it is the path the book prescribes (ch. 5).
- River's tables live in `cbs_core` and `cbs_gateway`. Its schema is applied through goose, from River's own migration SQL, so there is one migration path per database (verify the export command at step 2).

## 4. Deviations from the book's build order

The order of the 10 steps is kept. Four items move earlier, each for a stated reason:

- V1 `business_date` and `value_date` columns, the calendar's current business date and the close-day command are in step 1, not step 4 or 5. Postings cannot be rewritten later.
- V2 The `Clock` interface is in step 1. Step 5 adds per-tenant time travel and the simulator on top of it.
- V3 Field encryption and the typed metadata registry are in step 1. The stored form of an append-only row and the hash over it cannot change afterwards.
- V4 Staff sign-in (Dex, go-oidc) and service mTLS arrive with step 2, the first step with a second process and a human actor.

## 5. Milestones

### Step 1. Ledger

**Scope.** Tenants, assets, entities, calendars, ledger accounts, transactions, postings, holds, idempotency, the hash chain, the business date marker, the invariant monitor, and tables shaped for publication from the write-ahead log. No Core, no broker.

**Conventions.**

- An amount is a positive integer in the asset's smallest unit. Direction is `D` or `C`.
- A balance is credits minus debits, signed, for every account. Debit-normal internal accounts read negative. There is one account type (ch. 2).
- `available = booked - pending_debit - reserved + credit_limit`. A debit, a new hold or a raised hold on a checked account is rejected when it would make `available` negative, or lower than a floor passed with the command.
- The Ledger takes internal ids only. It knows nothing of products, identifiers or parties.
- Ids are UUIDv7 generated in Go by `platform/id` from the `Clock` and `crypto/rand`. No database round trip before hashing, and test time controls them.
- Tenant: `platform/tenant` has a `Resolver` interface. In step 1 it reads a trusted `Cbs-Tenant` header; the Ledger listens on localhost only. From step 2 the header is accepted only on a connection whose client certificate is Core's, and Core takes the tenant from the caller's credential (ch. 6).

**Tables** (`cbs_ledger`; all except `tenants` start with `tenant_id`).

| Table | Kind | Columns beyond `tenant_id` |
| --- | --- | --- |
| `tenants` | mutable, no RLS, ids only | `tenant_id`, `status` |
| `assets` | mutable | `asset_id`, `code` (unique per tenant), `class`, `scale`, `rounding`, `min_unit`, `calendar_id`, `status` |
| `entities` | mutable | `entity_id`, `code` |
| `calendars` | mutable | `calendar_id`, `current_business_date` |
| `day_closes` | append-only | `calendar_id`, `business_date`, `next_business_date`, `closed_at` |
| `accounts` | mutable | `account_id`, `entity_id`, `asset_id`, `checked`, `block_debits`, `block_credits`, `sweep_hold_id`, `type_code_allowlist`, `status`, `created_at` |
| `balances` | mutable, the row lock | `account_id`, `booked`, `pending_debit`, `reserved`, `credit_limit`, `last_seq`, `last_hash` |
| `commands` | append-only | `idempotency_key` (PK with tenant), `command_type`, `request_hash`, `outcome` (accepted, rejected), `transaction_id`, `hold_id`, `rejection_reason`, `response`, `actor`, `correlation_id`, `causation_id`, `traceparent`, `received_at` |
| `transactions` | append-only, partitioned by `booked_at` | `transaction_id`, `idempotency_key`, `type_code`, `reverses_transaction_id`, `hold_id`, `booked_at`, `metadata` (non-personal values), `metadata_field_hashes`, `metadata_hash`, `header_hash`, `correlation_id`, `causation_id`, `traceparent`, `actor` |
| `postings` | append-only, partitioned by `booked_at` | `account_id`, `seq`, `transaction_id`, `entity_id`, `asset_id`, `direction`, `amount`, `booked_at`, `business_date`, `value_date`, `balance_after`, `hash_version`, `hash` |
| `transaction_pii` | insert; delete by the redaction role only | `transaction_id`, `field`, `ciphertext` (value and salt together), `key_id` |
| `metadata_fields` | mutable | `field`, `type`, `classification` |
| `hold_events` | append-only, partitioned by `occurred_at` | `hold_id`, `event_seq`, `event` (created, adjusted, captured, released, expired), `account_id`, `entity_id`, `asset_id`, `hold_kind`, `amount_after`, `expires_at`, `rank`, `reason`, `external_ref`, `transaction_id`, `actor`, `correlation_id`, `causation_id`, `traceparent`, `occurred_at` |
| `open_holds` | mutable, small | `hold_id`, `account_id`, `hold_kind`, `amount`, `expires_at`, `rank`, `reason`, `external_ref` |
| `chain_roots` | append-only | `root_id`, `cut_at`, `root_hash`, `signature`, `key_id` |

Notes on the schema:

- `commands` is the idempotency store, the Ledger's command log and the source of `transaction.rejected`. Its primary key enforces invariant 3 in the database. Each row is written once, complete, at the end of the command. It is not partitioned, because a unique key on a partitioned table must contain the partition key. Pruning it is open question Q4.
- `request_hash` is SHA-256 over a canonical encoding written by hand in `ledger/internal/api`, in the same length-prefixed style as the chain. It is not a hash of Protobuf bytes, which are not canonical across library versions.
- A unique index on a partitioned table must contain the partition key, so `postings` is unique on `(tenant_id, account_id, seq, booked_at)`. Uniqueness of `seq` across partitions is not enforced by the database. It comes from assigning `seq = last_seq + 1` under the `balances` row lock, and the invariant monitor proves it.
- The limit lives on `balances` as `credit_limit`, not on `accounts`. It is read under the same lock as the balance, and the published `balances` row then carries everything `available` needs.
- A hold is a stream of `hold_events` plus one row in `open_holds` while it is open. That keeps holds append-only as the audit chapter requires.
- `pending_credit` is added to `balances` at step 8, where its first use is.
- Partitions: `ledger maintain`, a subcommand run with the owner role at deploy and daily, creates monthly partitions 6 months ahead. A missing partition fails every posting, so the monitor alerts when fewer than 2 future months exist. `testdb` calls the same code for the test clock's range. Partitions get no direct grants; all access goes through the parent, where the row-level security policy applies.

**Locking rule.** Every command that reads or changes anything about an account (posting, hold, constraints, close) first locks that account's `balances` row with `FOR UPDATE`, in account id order, and reads `accounts` and `open_holds` only after it. A posting or hold command takes `FOR SHARE` on its calendar rows before the balance locks; `CloseDay` takes `FOR UPDATE` on the calendar row. A posting therefore never commits with a business date that has already closed.

**The posting transaction** (`ledger/internal/posting`), one database transaction:

1. `pg_advisory_xact_lock` on a hash of tenant and idempotency key, then look the key up in `commands`. Found with the same `request_hash`: return the stored response. Found with another hash: error.
2. Lock calendar rows `FOR SHARE` in calendar id order, then the `balances` rows in account id order.
3. Validate: accounts open; posting asset and entity equal the account's; debits equal credits per entity and asset; restrictions; type-code allow-list; `available` on checked accounts.
4. Per posting: `seq = last_seq + 1`, `business_date` from the asset's calendar, compute `balance_after` and the chain hash.
5. Insert `transactions`, `postings`, `transaction_pii`. Update `balances`.
6. If a credited account has `sweep_hold_id`, raise that hold by the credit in the same transaction. This raise is exempt from the `available` check.
7. Insert the complete `commands` row. A business rejection also commits, with `outcome = rejected` and no postings.

Reversal is a new transaction with mirrored postings and `reverses_transaction_id`. One reversal per original is enforced with an advisory transaction lock on the original's id plus a lookup. The command states whether an overdraw is forced or rejected (ch. 9).

**Hold rules.**

- Kind `authorisation` adds to `pending_debit`. Kinds `earmark`, `seizure` and `collateral` add to `reserved`.
- Only an `authorisation` hold may carry `expires_at`. The expiry worker loops over `tenants`, sets the tenant, and claims expired rows with `FOR UPDATE SKIP LOCKED`.
- `CaptureHold` carries a full, balanced posting set in which the held account is debited by the captured amount. The Ledger lowers the hold by that amount and posts in one transaction. A required flag says whether the remainder is released or stays open.
- `ReleaseHold` is always allowed.
- `block_debits` rejects debit postings, new holds, raises and captures. **Proposal**; whether a seizure payout may capture on a blocked account is open question Q11.
- `CloseAccount` needs zero in all balances and no open hold. A closed account is read-only and never reopens.

**Hash chain, canonical form version 1. Proposal, to be reviewed before the first migration is merged** (the book lists it as undesigned, gap 8).

- Every hash input starts with a tag naming the kind of hash (field, metadata, header, posting, root, request), so no two kinds share an input.
- `field_hash = SHA-256(salt || canonical value)` per metadata field, 16 random bytes of salt per field. For a personal field the salt is stored inside the ciphertext, so database read access alone cannot test guesses against `field_hash`. Redaction deletes the `transaction_pii` row and keeps `field_hash`.
- `metadata_hash = SHA-256` over the `(field name, field_hash)` pairs sorted by name.
- `header_hash = SHA-256(transaction_id || idempotency_key || type_code || reverses_transaction_id || hold_id || actor || correlation_id || causation_id || metadata_hash)`.
- `posting hash = SHA-256(hash_version || prev_hash || tenant_id || account_id || seq || entity_id || asset_id || direction || amount || booked_at || business_date || value_date || header_hash)`. Every field is length-prefixed, `amount` is a decimal string, `booked_at` is UTC microseconds. The first `prev_hash` is 32 zero bytes.
- A root is the hash over a manifest of all `(account_id, last_seq, last_hash)` of a tenant at a cut. Root and signature go to `chain_roots`; root, signature and the manifest go to the `RootSink` interface. A restore is checked by recomputing each account's hash at the manifest's `last_seq` from postings. Dev implementations of `Signer` and `RootSink`: a key file and a local directory.

**API** (`cbs.ledger.v1.LedgerService`). Commands: `CreateCalendar`, `CreateAsset`, `SetAssetStatus`, `CreateEntity`, `DefineMetadataField`, `OpenAccount`, `SetAccountConstraints`, `CloseAccount`, `PostTransaction`, `ReverseTransaction`, `CreateHold`, `AdjustHold`, `CaptureHold`, `ReleaseHold`, `CloseDay` (calendar, the date being closed, which must equal the current one, and the next date). Queries: `GetBalances`, `ListPostings` (pages by `before_seq`), `ListHolds`, `GetTransaction`, `GetCommand` (by idempotency key; returns the stored outcome, including a rejection), `VerifyChain`. Every command takes an idempotency key and returns the new balances and sequence numbers. Amounts are strings. Tenants are created by `ledger admin create-tenant` with the owner role.

**Publication.** Migration creates publication `ledger_events` with `publish = 'insert, update'` and `publish_via_partition_root = true` on `transactions`, `postings`, `hold_events`, `commands`, `balances` and `transaction_pii`. `balances` is in it so an event can carry booked, pending, reserved and available after the change without extra columns on append-only rows. Nothing consumes it until step 3. The relay role has no `replication` entry in `pg_hba.conf`, so it cannot open a physical replication connection or take a base backup.

**Invariant monitor** (`ledger/internal/monitor`). The checks of P2 and P6 as functions over a tenant and a sample of accounts. Tests call them after every step; from step 2 a scheduled job runs them on a replica and publishes metrics (ch. 9).

**Tests that prove it.** All run as `ledger_app`, never as a superuser.

| Test | Proves |
| --- | --- |
| P1 rapid state machine: random commands (open, post balanced and unbalanced, multi-asset, multi-entity, reverse, hold create, adjust, capture, release, expire, set limit and restrictions, close day, close account, replay) against the real database and `model/` | After every step the database equals the model |
| P2 invariant 1, checked after every step in P1 | Debits equal credits per transaction, entity and asset; balances sum to zero per entity and asset; a transaction balanced per asset but not per entity is rejected |
| P3 invariant 2 | No append-only row differs from its first read; `UPDATE`, `DELETE` and `TRUNCATE` fail with a permission error |
| P4 invariant 3 | A replay returns the identical response and adds no row; the same key with another payload is an error; 50 concurrent sends of one key produce one transaction; two concurrent reversals of one original produce one |
| P5 invariant 4 | Under N concurrent clients no checked account is ever seen with negative `available`; K clients racing to spend one balance succeed exactly as often as the balance allows; a limit cut or a block racing a debit never lets the debit through against the old value |
| P6 invariant 5 | `seq` per account is 1 to n with no gap, also across a month boundary; stored balance equals the sum of postings; `VerifyChain` passes; flipping one byte in a copy makes it fail |
| P7 sweep flag | A credit to a swept account is never spendable between commit and reserve; a credit to an overdrawn swept account is accepted |
| P8 tenant isolation | With tenant A set, no statement reads or writes a row of tenant B; with no tenant set, every statement fails |
| P9 logical decoding through `pglogrepl` on `ledger_events` | Every committed transaction appears once, in commit order, with all its postings and the resulting `balances` rows, under the parent table names |
| P10 redaction | After a personal field is deleted by the redaction role, `VerifyChain` still passes |
| P11 day close | With `CloseDay` racing postings, `business_date` never decreases along an account's `seq` |
| B1 Go benchmark, recorded and not gated | Baseline posting rate, including many writers on one unchecked internal account and the cost of the shared calendar lock |

A test that moves money asserts the full posting set, not only balances (ch. 9).

**Done when.** `make test` and `make test-prop` pass locally and in CI. `make up && make demo-ledger` starts Postgres and the Ledger, then over HTTP/JSON creates a tenant, a calendar, an asset and two accounts, posts, holds, captures, reverses, closes a day, and `VerifyChain` passes. The canonical hash form has been reviewed.

### Step 2. Core: account lifecycle and a current account

**Scope.** Intent and outcome around every Ledger call, with a recovery job. Account lifecycle (open, activate behind a party-status flag, block, unblock, close as a process). Party roles. One hand-written product: a current account with a monthly fee and an overdraft limit. Maker-checker. Command log and read audit. Business calendars and the close-day driver. The failed-job queue. The invariant monitor as a scheduled job. The console.

**Packages.** `core/internal/`: `accounts` (contract with N ledger accounts), `products/currentaccount`, `intents`, `approvals`, `commandlog`, `readaudit`, `calendar`, `postingrules` (type code to internal accounts and GL codes), `scheduler` (River workers), `outbox`, `authz`, `ledgerclient`. `console/` with templ and htmx.

**Tables** (`cbs_core`). `accounts`, `account_ledger_accounts`, `party_roles`, `account_state_history`, `products`, `product_versions`, `intents`, `command_log`, `read_audit`, `approvals`, `calendars`, `calendar_days`, `posting_rules`, `internal_accounts`, `fee_charges`, `tenant_flags`, `outbox` (partitioned by day), River's tables.

**Also.** mTLS between Core and Ledger with an allow-list of caller and operation. Dex in Compose with static maker and checker users.

**Tests.** Crash between intent and outcome converges through the recovery job with the same key. Closure reaches zero balance, no holds, no pending items. Fee golden files across month ends, including the insufficient-funds options. Authorisation matrix for every command and role. Maker cannot approve their own request. Contract tests between Core and Ledger gate both pipelines. Every end-to-end test ends with the Ledger invariant checks.

**Done when.** From the console a maker opens a current account and a checker approves; a posting, a fee run, a block, a manual adjustment and a closure work; a stuck intent appears in its queue and is resolved there.

### Step 3. Event contract, identifier registry, gateway with a simulated rail

**Scope.** Event envelope and the payloads for what exists so far, in `api/proto/cbs/events/v1`, with `buf breaking` gating CI. The relay: Ledger tables and Core's outbox to Redpanda, `balance.changed` derived from `transaction.posted`. Signed webhooks with retries. The public edge with per-tenant credentials and scopes. The identifier registry in Core with a number range, check digits, states and history. A simulated rail adapter that resolves identifiers, posts or books to suspense, and runs hold, capture, settle and return. Topics per tenant, with personal fields only on restricted topics; the relay decrypts `transaction_pii` through the `KeyProvider`. The dead-letter queue, parking a whole account's stream. Pre-commit hooks: the contract in `ports/v1`, a timeout and a fail-open or fail-closed policy per transaction type, the decision stored with the command, `screening.decision_recorded`, and a simulated screening hook (R2). `asset.added` and `asset.status_changed` from Core's asset commands.

**Packages.** `gateway/internal/`: `relay`, `edge`, `webhooks`, `identcache`, `adapters/simrail`. `core/internal/`: `identifiers`, `suspense`.

**Tables.** `cbs_core`: `identifiers`, `identifier_history`, `number_ranges`, `assets`, `entities`, `suspense_items`, `hook_policies`, `hook_decisions`. `cbs_gateway`: `webhook_endpoints`, `webhook_deliveries`, `credentials`, `simrail_payments`, River's tables.

**Multi-entity chunk** (section 1.3). Before suspense and the simulated rail, whose internal accounts are per entity.

- M1 Entity registry. `cbs_core`: `entities` (`entity_id`, `code`, `name`, `country`, `functional_currency`, `bank_code`, `account_digits`, `status`); `products.entity_id` with the code unique per tenant and entity (E5). `CreateEntity` (maker-checker) creates the Ledger's entity and its number range; a job then opens an internal account for every code the posting rules name and every active asset, under keys fixed by entity, asset and code, and makes the entity active. The same job gives a new asset its internal accounts in every entity. `BootstrapTenant` writes the row of `MAIN` and keeps its keys `core-bootstrap:<step>`. `CopyProduct` to another entity. `ListEntities`. `OpenAccount` names entity and product code. Migration: an `entities` row per distinct `product_versions.entity_id`, code `MAIN`, country and bank code from its number range, name and functional currency empty until M3 needs them. Extending or replacing a number range stays open (G147).

**Tests.** A second entity is created half way, the process is killed and repeated, and ends with the same ids; an account opened in it has an IBAN of its own range, and a tenant from before M1 behaves as before. Kill and restart the relay at random points: every event is published at least once and in order per account. A rail file delivered twice posts once. Unknown and closed accounts go to suspense, and the suspense balance equals the open items. A retired identifier is never reissued. A stalled hook follows its fail policy, and a veto reaches no Ledger call. The rail simulator misbehaves on purpose: duplicates, late returns, reordered callbacks.

**Done when.** An inbound payment on the simulated rail resolves an account number, posts, and arrives on a webhook with a valid signature; the synthetic-tenant check (ch. 9) runs every minute in Compose.

### Step 4. Warehouse feed and daily control snapshot

**Scope.** Ledger: per-account day snapshots for accounts with activity, booking-date closing balance, control totals per asset and entity, signed control snapshot export. Core: `business_day.closed` with the totals; the daily GL feed per GL code, asset, entity and business date; the period lock date per entity with `accounting_period.closed` and `accounting_period.reopened`; the subledger trial balance from snapshots (gap 7). Reference warehouse: raw event table, balance views, daily comparison, break events and their repair queue in the console.

**Tables.** `cbs_ledger`: `account_day_snapshots`, `control_snapshots`. `cbs_core`: `reconciliation_breaks`, `gl_feed`, `period_locks`. `cbs_warehouse`: `raw_events`, views.

**Multi-entity chunks** (section 1.3). Before the feed, so the feed, the period lock and the control totals are tested with two entities. M1 is in step 3.

- M2 Staff and parties per entity. `staff_entities (subject, entity_id)`; a subject without the account's entity is refused, and lists are filtered (E1). `approvals.entity_id`: the checker needs the entity too. Tenant-wide commands (`CreateEntity`, `AddAsset`, `SetCalendarDay`, queues without an account) need every entity of the tenant. `parties` keyed by party and entity (E2). Console: an entities page, the entity on every account and approval, a filter. Migration: existing staff get the tenant's entity, existing parties and approvals too.
- M3 Entity on events, branches. `Event.entity_id` (E6): the account's, the product's or empty for a tenant-wide event; a consumer reads empty on an old event as the only entity. `cbs_gateway`: `credentials.entities` and `webhook_endpoints.entities`, NULL for all; the Gateway drops what the endpoint may not see, and a transaction that posts to two entities goes to both. `cbs_core`: `branches (entity_id, code)`, `accounts.branch_code` with history, `account.branch_changed` (E7). The GL feed gains the branch column and names the entity's functional currency; amounts stay in the asset. The feed of an entity and date is complete when every calendar of an asset the entity has accounts in has closed.

**Tests.** Drop or duplicate an event on purpose: the next day's comparison reports a break. Replay from the broker rebuilds the warehouse to the same totals. The authorisation matrix of step 2 runs per entity: staff of one entity cannot read, enter or approve for the other. A tenant migrated from before M1 behaves as before. An endpoint limited to one entity receives nothing of the other. The feed and the control totals of two entities each balance on their own.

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

**Tests.** Both products, re-expressed as definitions, pass their step 2 and step 5 golden files unchanged. A new block version does not change a past or in-flight period.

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

## 6. Open questions

Blocking step 1:

- Q2 Review of the canonical hash form in step 1.

To settle at the step named:

- Q3 (step 1 result, step 10 decision) Hot accounts against the gapless sequence. Step 1 keeps every account synchronous; `checked = false` skips only the balance check. B1 shows how soon the asynchronous aggregator is needed.
- Q4 (step 10) Pruning `commands`: the idempotency window, and how a late replay past it is recognised and rejected.
- Q5 (step 3) A transaction touches several accounts but events are ordered per account. Proposal to confirm: one message per affected account, each carrying the whole transaction.
- Q6 (step 3) Whether Dex issues client-credentials tokens. If not, channels authenticate with mTLS in dev, which the book allows.
- Q7 (step 5) The simulator runs against a real Postgres, so `testing/synctest` cannot make it fully deterministic. Decide how much determinism is enough, or whether the simulator needs an in-memory store.
- Q8 (step 6) Expression language for rule expressions: a library or a small own evaluator.
- Q9 (step 8) Which test network and which custody simulator or sandbox.
- Q10 (step 10) Every vendor choice listed under step 10.
- Q11 (step 6) Whether a capture is allowed on an account with `block_debits`, for a seizure payout or a card settlement after a block.
- Q12 (step 3) `hold_events` records `adjusted`, but the event catalogue has no `hold.adjusted`. Add it to the catalogue or fold it into another event.
- Q13 (step 3) Personal fields on restricted topics mean the relay holds a decryption key. Confirm, or publish ciphertext and let entitled consumers decrypt.

Unverified facts about tools, to check when first used: River's migration SQL export and whether its scheduling can follow the injected clock (affects Q7); whether `sqlc` under `go tool` needs a C compiler; whether logical decoding ignores row-level security for the relay role; whether dropping a per-test database is blocked by a leftover replication slot.

Design gaps the book has not written yet: party-level limits across accounts, time zones of a business day, build versus buy.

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
