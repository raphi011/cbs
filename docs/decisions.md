# Decisions and rules

Why the code is as it is, where the code does not say, and the rules it follows. What the code does (flags, limits, status codes, the shape of an API) is not listed: the code, the `.proto` comments and the tests say it. "(user)" marks the user's decisions; the rest were made during the build and are open to change. Ids are never renumbered; an entry that stops being true is deleted.

Id families: T tools, E entities, L legal questions, C and D build decisions, S schema, R hash form and locks. The book's own decisions (D1 to D16, ch. 12) are cited as "book D2".

## Tools

| # | Concern | Decision | Why |
| --- | --- | --- | --- |
| T1 | Language, database | Go, PostgreSQL | Given |
| T2 | SQL access | `pgx` v5 + `sqlc` | pgx for numeric, COPY, logical replication; sqlc keeps statement shape and locking visible |
| T3 | Migrations | `goose`, plain SQL, embedded | Per-file no-transaction flag for online index builds; fits expand, migrate, contract (ch. 10) |
| T4 | API and transport | Protobuf + `buf` + ConnectRPC | One IDL for commands, queries, events; gRPC and HTTP/JSON from one handler |
| T5 | Event schema registry | `api/proto` in the repo, `buf breaking` in CI | Git is the registry (ch. 5). A server when third-party producers exist |
| T6 | Broker | Kafka protocol; Redpanda in dev and CI, `franz-go`. Production vendor open | Partition by account, long retention, ACLs per topic |
| T7 | WAL relay | Own relay on `pglogrepl`, `pgoutput` | The mapping from rows to events is custom logic. No JVM |
| T8 | Property tests | `pgregory.net/rapid` | State machines with shrinking |
| T9 | Test database | One Postgres from Compose, in CI too; a database per test from a migrated template | No library |
| T10 | Telemetry | OpenTelemetry SDK, OTLP; `log/slog`. No backend in `compose.yaml` yet | Code depends on OTLP only |
| T11 | CI | GitHub Actions: vet, golangci-lint with depguard, `go test -race`, buf lint and breaking, `sqlc diff`, govulncheck | |
| T12 | Containers | One `Dockerfile`, a distroless target per binary; Compose profile `stack`. Tests, `make run` and `make smoke` run the services as processes. Orchestrator at step 10 | |
| T13 | Console | `templ` + `htmx`, server-rendered | No Node toolchain |
| T14 | AuthN | `go-oidc` + `oauth2`, Dex in dev and CI; mTLS between services | Real identities for maker-checker |
| T15 | Jobs | River | Transactional enqueue with Core's state, retries, unique jobs |
| T16 | Reference warehouse | A Postgres database and a Go consumer | Proves the contract and the daily control with no new tool |
| T17 | Tasks, tool pinning | `Makefile`; tools in `go.mod`, run as `go tool` | Nothing to install besides Go and Docker |

Standard library or Postgres instead of a dependency: amounts as `numeric(38,0)` and `math/big.Int`; UUIDv7 in `platform/id`; `crypto/sha256` and `ed25519` behind `Signer`; tenant isolation by row-level security and append-only by grants; declarative partitions created by `maintain`; authorisation in Go; config by `flag` and environment; hold expiry by `FOR UPDATE SKIP LOCKED` in a goroutine (River in Core and Gateway only).

## Several legal entities in one tenant

The design is in ch. 9 (legal entities and branches), decided with the user. The build is M1 to M6 in `roadmap.md`.

Legal questions. L1, L2, L5 and L7 are assumptions of the user (2026-12-05), not legal advice; the others are to answer before M4:

- L1 May staff and systems of one group bank see the other's customer data, and is a check in Core an accepted control? Assumed: no access without the entity, and the check in Core is the control.
- L2 May one bank rely on the other's KYC, and what must the relying bank hold? Assumed: yes. One verification status per party and tenant; what the relying bank must hold is not modelled.
- L3 Is a book transfer between two licensed banks without a payment system allowed, and how is it reported?
- L4 Intercompany balances: large-exposure limits, open overnight, settlement.
- L5 One business date and cut-off for two banks: accepted by both supervisors and customer terms? Assumed: accepted.
- L6 Must each bank be separable on its own, with its own export, keys and audit trail?
- L7 Data location and retention per bank and country; one database and topic for both? Assumed: accepted.
- L8 When is a branch its own book, and does a foreign branch's number range come from the host country?

## Repository and database rules

- Each service keeps its code under its own `internal/`. The Ledger, Core and the console export one package, `app`; the Gateway has none. `depguard` adds: `app` only from that service's `cmd`, `e2e/` and `sim/`; a `store` only from its module; test-database packages from tests only; `platform` imports no service; Gateway and console import no service.
- One database per service (`cbs_ledger`, `cbs_core`, `cbs_gateway`, later `cbs_warehouse`); no foreign keys, views or queries across them. The one exception: the relay reads the Ledger's and Core's publications, declared in their migrations (ch. 5).
- Up to four roles per database, created by `compose/initdb` (a Postgres volume from before a role existed needs `make down && make up`): `_owner` migrates and maintains partitions; `_app` runs the service, `INSERT` and `SELECT` only on append-only tables; `_relay` has `REPLICATION` and `SELECT` on the published tables; `_redaction` (Ledger only) deletes personal data and nothing else. No service role bypasses row-level security; `cbs_viewer`, the dev viewer, does.
- Row-level security is enabled and forced on every table with `tenant_id = current_setting('cbs.tenant_id')::uuid`; `platform/tenant` sets it per transaction. Exceptions: D74. Jobs that span tenants loop over the tenant list.
- `READ COMMITTED`, every read of mutable state under a lock, in a fixed order. Ledger: R2. Core: the command's key, then the account, then an identifier, then a suspense item, then the sequence of an event stream (C146). The race tests are the check.
- Partitioned from the first migration: postings and transactions by `booked_at` month, hold events by `occurred_at` month, Core's and the Gateway's outbox and both `idempotency_keys` by day. `maintain` creates them ahead (6 months; 90 days; the Ledger's keys through the last of those months); the Ledger's monitor alerts below 2 future months. Partitioned tables only gain nullable columns.
- River's tables live in `cbs_core` and `cbs_gateway`, applied through goose from River's own SQL (D48).

## Ledger

- C10 A rejection is a normal response with `rejection_reason` set, stored and replayed like any other. A malformed request, an undefined metadata field or a failed registry command is a Connect error and leaves no `commands` row, so the key can be used again.
- C20 Every refusal that depends on the state of an account, hold, transaction or calendar is a stored rejection, for every command but the registry's.
- C21 `SetAccountConstraints` replaces all constraints at once; Core has to restate what it keeps.
- C22 The funds rule is on `available`, not on the balance: a checked account rejects a change only if it lowers `available` and leaves it below the floor. So a capture on an overdrawn account and a hold of 0 are accepted, and the sweep needs no exemption.
- C165 (user) The other check of a checked account mirrors C22: a debit-normal one rejects a change only if it raises booked and leaves it above zero (`credit_exceeds_balance`). It is decided after the funds of every account, and `OVERDRAW_FORCE` does not lift it (D54). The normal side is not in the hash chain: it is the account's, not a posting's.
- C166 Core names an internal account code with its side in `internal_account_codes` before a rule or an account uses it; the Ledger account of a new entity is opened from that row. Internal accounts stay unchecked, so the side is a statement for reconciliation, not a constraint.
- C153 `VerifyChain` accepts a field hash without a value only for a field `metadata_fields` classifies as personal: only personal values are ever redacted. `ledger_app` cannot update `metadata_fields` or `entities`, so a classification cannot undo the check.
- D4 `ledger_redaction` has column `SELECT` on the keys of `transaction_pii`, which `DELETE ... WHERE` needs; it cannot read the value or the salt.
- D5 The idempotency lock and `commands` are in `ledger/internal/api` (`service.run`), not in `posting`: they are the same for every command, and stored responses are API forms.
- D8 `open_holds.last_event_seq` gives the next `event_seq` under the balance lock, instead of a scan of `hold_events` over all partitions.
- D9 `CaptureHold` is `posting.Post` with `Input.Capture`: `posting` imports `holds` for the sweep, so `holds` cannot import `posting`.
- D11 Two reads before the balance lock, both of values that never change: a hold command finds its calendar through `accounts.asset_id`, and the expiry worker lists accounts with expired holds.
- D13 The calendar lock is advisory (shared for postings and holds, exclusive for `CloseDay`), not a row lock: Postgres grants `FOR SHARE` past a waiting `FOR UPDATE`, so overlapping postings starved the close. The business date is read in a statement after the lock. A posting takes calendar locks in id order, else two cross-calendar postings could queue behind each other's close until `deadlock_timeout`; untested.
- D54 `OVERDRAW_FORCE` skips the funds check and nothing else: for the `overdraw` fee option and the book's forced overdraw (G63).

## Core: command path and identity

- C47 Transaction 1: the idempotency lock, `command_log`, `intents`, the command's checks. A refusal needing no Ledger call goes to `command_log` at once; anything else is an intent holding the Ledger request under the key `core:<intent id>`. The Ledger is called after commit. Transaction 2: the lock again, the outcome, the `command_log` row, the intent done. Same key with another payload: `already_exists`.
- C48 A failed or unanswered Ledger call is `unavailable` to the caller, without the Ledger's text; the intent stays pending. An error of Core's database is `internal` without its text, and logged.
- C50 (user) Amounts are integer strings in the smallest unit in every contract, the edge and the events too: one byte form per value for hashes and idempotency, and more precision than the asset has cannot be sent. A decimal is a presentation, made by the client from the scale Core serves (C159); a rail's decimal form is its adapter's.
- C53 (user) A posting rule is its legs (`posting_rule_legs`), each a direction, a GL code and the customer's account or an internal account by code. A rule has one customer leg or none. Transfers between customers are M4.
- C54 (user) The bootstrap calls the Ledger under fixed keys (`core-bootstrap:<step>`), so a half run repeats on the same day; a tenant that has the product is left alone.
- C57 The console shows and takes decimals with the asset's code, from `ListAssets`. Typed decimal places beyond the scale are refused, not rounded; an asset Core did not list is shown in integers and says so. Refusing is not confirmed by the user.
- C65 An unmapped Ledger error is logged with its text and answered `internal error`. Mapped unique and foreign key violations name the constraint.
- C69 Callers present the ID token, made out to the console's client id: Dex's access tokens are not meant for a third party. Core checks signature, issuer, audience, expiry per request, then `staff_roles`.
- C71 (user) `staff_roles`: one tenant and one role per subject, with its entities (C174); read to find the tenant, so no row-level security; written by `core admin set-staff-role` as the owner. Takes effect with the next request.
- C174 (user) Staff and entities: `staff_roles.all_entities`, or the rows of `staff_entities`. The grant of all is its own fact, not the set of today's entities: a new entity would otherwise take the tenant-wide commands from everyone until an administrator acted. `set-staff-role` without entity codes grants all.
- C175 The entity check is in `core/internal/api/access.go`. A command is checked in `run` after `prepare`, by the account `prepare` names or as tenant-wide by its type, so a refusal keeps nothing: no key, no log row, no read audit. A command without an account checks for itself (`request` for an opening and the return of a suspense item, `copyProduct`). Lists filter in SQL. A service and the scheduler have every entity.
- C176 An approval carries the entity of its command (`approvals.entity_id`, NULL for the whole tenant); `decide` checks it before anything else, so `Reject` needs it too.
- C177 (user) Tenant-wide, needing every entity: the entity, asset, calendar and hook policy commands, `RetryJob` and `ListFailedJobs` (one queue, mostly of jobs without an account), and a stuck intent that names no existing account. Open to every role: `SetPartyStatus` (L2: the status is the group's, and verifying activates accounts of every entity), and the lists of entities, assets, calendars and hook policies.
- C178 (user) `MoveIdentifier` across entities is `entity_mismatch`: an IBAN carries the bank code of the entity that issued it. It also keeps an identifier's history within one entity.
- D28 Intent, Ledger call and outcome are orchestrated in `core/internal/api`, not in `intents` (as D5). `intents.Recover` calls back into the API.
- D35 Mutual TLS is on the Ledger's listener only. Core's listener for staff is plain and loopback only; its callers present a token.
- D36, D40 The mTLS allow-list and the role check are HTTP middleware, not Connect interceptors: the certificate and the caller are on the `http.Request`.
- D38 The span interceptor is 20 lines in `platform/telemetry`, not `otelconnect`: unary calls only.

## Core: lifecycle, maker-checker, scheduler, fees

- C77 (user) An approval stores the maker's command as a `PendingCommand` and changes nothing else. `Approve` marks it and executes the command in the same step, as the checker's command. Decided once: if the approved command is then refused, the maker asks again.
- C79 (user) The decider must not be the maker (`own_request`, and a CHECK). The actor at the Ledger is the checker; the maker is on the approval.
- C80 (user) A party is `unverified` or `verified`, its id the customer master's. `SetPartyStatus` needs no checker (in production the identity check calls it). An opened account is `pending` until its owner is verified; verifying activates the pending accounts; taking it back deactivates nothing. The last owner cannot be removed.
- C182 (user) A party's kind (book D18) comes with `SetPartyStatus`, not with a command of its own: the customer master tells Core about a party in one call, and the identity check that sets the status knows what it checked. Every call names the kind, so a caller cannot change it by leaving it out; another kind is `party_kind_fixed`. `OpenAccount` and `SetPartyRole` no longer make an unknown party known (`party_not_found`): they could not say its kind. A tenant starts with `current_account` for natural and `business_account` for legal persons, the same terms, so both kinds can open something before step 6 has product definitions. Joint holders and beneficiaries may be legal persons; only the signatory is restricted. No event names the kind: reporting reads it from the customer master (ch. 9).
- C183 (user) The signing rule (ch. 9) is built as data before anything asks for a signature: classes A and B on `party_roles`, clauses per account version in `signing_rule_clauses`, the product's default in `product_signing_clauses`. A rule is refused unless the account's signers are enough for every clause, at the opening, at `SetSigningRule` and at every `SetPartyRole`, so the later check of a signature never meets a rule that cannot be met. Two classes, because a mandate with three is rare and a third is a CHECK and an enum value. The amount of a clause is in the account's asset. `SetSigningRule` and a class on `SetPartyRole` need a checker and emit events; the opening's signers and rule ride on `account.opened`, not on events of their own. A signer at the opening who is not the owner becomes a signatory. A signer need not be verified: that is checked when a signature is (G209).
- C179 (user) An opening runs straight through when a service calls it (`straightThrough` in `core/internal/api/lifecycle.go`), and needs a checker when staff ask (ch. 6). The rule is per command and caller kind, not per caller: a service allowed `SetHookPolicy` or `CreateEntity` would otherwise change configuration with no second person. The straight-through path runs `execute` in the request's transaction, as `Approve` would, so both paths open the same account; its answer carries `account_id`, which only `Approve` had before. `make run` and `make smoke` open the customers' accounts through the onboarding certificate; the synthetic account of the Compose stack is the bank's own and is opened by staff.
- C81 Core keeps the constraints the Ledger last accepted on the account's row and sends the full set (C21). While one constraint intent of the account is pending, another is `aborted`, so two cannot reach the Ledger out of order.
- C84 (user) An approved closure is `closing`: the Ledger gets an allow-list of the adjustment codes (and `FEE`, C102), not a credit block, so a negative residual can still be collected. `CompleteClosure` sends the Ledger's `CloseAccount`; the scheduler calls it (C94).
- C87 An intent whose recovery fails 10 times (about five minutes) is `stuck`. A replay of a stuck intent's command is `unavailable`, of a failed one `aborted`, neither sent: a command sent long after it was asked could execute then.
- C88 `ResolveIntent` asks the Ledger's `GetCommand`: executed there, the stored answer becomes the outcome; never seen, the intent is `failed` and the command can be entered again under a new key. It never sends the command again.
- C90 (user) River on the wall clock. Two periodic jobs span the tenants: `recover_intents` and `dispatch`. The dispatch derives what is due from the state each time and inserts `close_day` and `complete_closure` jobs, unique by arguments. River's tables have no tenant column; a job names its tenant in its arguments.
- C91 (user) A calendar has cut-off, zone and weekdays; `calendar_days` holds the exceptions. The next business date is within a year. A cut-off of 00:00 is refused.
- C94 `complete_closure` sends `CompleteClosure` as `core:scheduler` under `scheduler:<job id>` once booked is 0 and no hold is open; otherwise the next dispatch asks again.
- C97 (user) A fee is for a calendar month, owed once the product calendar's business date is past it: due on the first business date after month end. Nothing for a running month except at closure (C102).
- C99 A closing account defers nothing: `defer` books like `overdraw`, since its closure brings the balance to zero anyway.
- C100 A deferred fee stays an open `fee_charges` row, with no posting and no receivable account. A later run collects it, in full or not at all, oldest first.
- C102 A closing account owes up to the day its closure was approved, at once. `CompleteClosure` refuses with `fees_due` while anything is owed.
- D49 The day close is not a command through `Service.run`: the `close_day` job calls the Ledger under a key fixed by calendar and date, then moves Core's calendar. The fixed key makes any number of runs one close, and a failure lands in one repair queue instead of two. It leaves no `command_log` row (G83).
- D52 `scheduler` has no sqlc `store`: it owns no table and uses River's client, in the caller's transaction where it matters.
- D55 `fees.Due` joins tables of four modules, against the module rule: it only lists candidates, and a query per module would read every account per pass. `ChargeFee` decides through the modules.

## Events, relay, webhooks, edge

- (user) One `transaction.posted` per affected account; `hold.adjusted` is an event; personal fields in clear on the restricted topic only; two topics per tenant; the aggregate and sequence of the Ledger's events are its account and `seq`; `commands.account_id` on a rejection.
- (user) Webhooks: parking per endpoint and key; an endpoint is public or restricted for good; https targets at public addresses; registration through `gateway admin` and the edge. The edge: client credentials at Dex, scopes, operations and transport as built.
- C111 No event for: a request for approval, `Reject`, a rejection, a replay, `SetPartyStatus`, `SetCalendarDay`, `ResolveIntent`, a manual adjustment, any posting (the Ledger's `transaction.posted`). `config.change_approved`, `access.sensitive_read`, `product.version_published` and `tenant.onboarded` have a change in Core and no event yet.
- C123 `gateway webhooks` is the consumer group `cbs-webhooks` on every topic matching the relay's names (ch. 5 feeds webhooks from the broker; the user was not asked). It commits an offset once the event has its delivery rows. One group belongs to one Gateway database.
- C167 Every `postings` and `hold_events` row carries the account's stored balance as it left it, so `ledger_events` publishes append-only tables only, by column list, inserts only. In one transaction the postings come first and carry the hold components from before it; its hold events follow, each with its own result and the final booked. The relay takes an account's balance from the last such row. The relay names the columns it reads (`ledgerColumns`) and stops on a table that lacks one; the Ledger's `TestPublication` pins the list. Checked per row: Postgres also describes the partition a row came from.
- C168 Idempotency window (ch. 10), the same in the Ledger and Core (`platform/idempotency`): `issued_at` is outside the request hash, so a retry may restamp; a retry that resends the first time is refused once the window has passed, one that restamps is answered from the stored row until its key is dropped. Outside the window is `out_of_range`, checked before the transaction, so nothing is logged for it. Window and margin are 24 h each (`LEDGER_`/`CORE_IDEMPOTENCY_WINDOW`, `_MARGIN`), the allowed clock skew ahead 1 min; the margin must exceed the skew. A Ledger request carries the time of its intent, so recovery cannot execute a command long after it was asked. The console stamps a form when it is sent, not when it is shown.
- C169 The key and the log are two tables: `idempotency_keys` (by day of receipt, dropped whole) points at `commands`, which is kept under an id of its own. The lookup reads keys received since now less window and margin, so a dropped partition and a late `maintain` give the same answer. The advisory lock per key (R2) still serialises the lookup and the insert. In Core the key points at a command id that is the intent's id while the command has no outcome and the log row's after, so `intents` needs no unique key of its own.
- C170 The Gateway's outbox (ch. 4) is Core's in form, with `aggregate_id` as text: an adapter's payment has no id of Core's, so its events are keyed `<adapter>:<reference>`, and carry the reference as `correlation_id`, as the commands the adapter sends Core do. `payment.returned` covers a payment in that is refused as well as one returned out of suspense or back after its capture: each goes back the way it came. One relay reads the three databases; `gateway_relay` is its role in the Gateway's.
- C171 An endpoint's signing key is made with the endpoint and stored as its seed under AES-256-GCM, with tenant and endpoint id as the associated data: a wrapped key copied to another row does not unwrap. The sender unwraps a key once per process, because the book's reason for a key per endpoint is that deliveries are too many for the key service. `gateway admin public-key` is gone: `AddEndpoint` and `ListEndpoints` give the key.
- C172 Veto action divert (ch. 4): the policy names the type code whose rule books the money to `suspense_screening`, because only the caller's rules know where a vetoed credit came from (the rail's settlement account). The diverted Ledger request and the item's id are built with the intent, before the hook is asked, and sent under the intent's own Ledger key: the stored decision says which of the two requests that key was used for, so a retry repeats it. The command is logged as rejected with `screening_diverted` and the item's id; a policy whose divert type has no rule rejects every command of the type, since a veto would have nowhere to put the money. No caller opens a screening item.
- C173 Full freeze (ch. 2) is one Ledger call: `SetAccountConstraints` with `open_sweep_hold` blocks debits, opens the hold and points the sweep flag at it in one transaction, and `release_sweep_hold` undoes it the same way. Two calls (hold, then constraints) would leave a moment in which a credit lands outside the hold or the overdraft is drawn, and Core has one Ledger call per intent. The hold takes the account's own free money, not the credit limit, and `block_debits` does not stop it: it is the constraint's hold, not a spend. In Core `accounts.freeze_hold_id` is the frozen state and every change of constraints restates it as the sweep hold; the freeze holds its debit block (`UnblockAccount` answers `account_frozen`), and unfreezing lifts a debit block set before it too. No new event type: a freeze is a block type (ch. 6), so `account.blocked` and `account.unblocked` carry `frozen`. A screening item ends `frozen` only on an account that is frozen already: the freeze is its own decision with its own checker, and one approval could not do both in one Ledger transaction.
- D61 `outbox_sequences` is its own table: aggregates are not all accounts.
- D62 Events are appended in `core/internal/api`, where outcomes are recorded (as D28).
- D65 The relay has no database: its position is the replication slot. No `gateway/app`.
- D70 The relay writes to the log of the database it reads (a logical message per interval, its slot); neither needs a grant.
- D73 No table of streams: a parked stream is a parked row.

## Identifiers, assets, entities, suspense, hooks

- (user) The IBAN scheme with a number range per entity; the lifecycle, types and commands of identifiers; asset commands without a checker; the Gateway at Core's listener for services; Core knows no rail; maker and checker for `ClearSuspenseItem`.
- C146 Lock order in Core: account, then identifier, then suspense item, then a stream's sequence. `RetireIdentifier` reads the identifier, locks its account, locks the identifier, and answers `aborted` if it moved in between.
- C154 (user) Hooks run in the Gateway (`gateway hooks`), called by Core over mTLS. Only `PostTransaction` and `CreateHold` ask, so a payment out is asked before its amount is held. Every `SetHookPolicy` needs a checker. A failure under fail-closed rejects; no queue.
- C155 The hook's decision is stored in its own transaction under the command's key before the command goes on, and the first stored stands. The intent carries the hook request and the policy version of when the command came in. A vetoed command is recorded as one the Ledger refused.
- C180 (user) The fraud scorer's features come from the events, not from a log of what the hook was asked: an ask says nothing of whether the payment was booked, and only the events carry the credits. The copy is in `cbs_gateway` because a hook reads no other service's database. It scores the type codes it is configured with, since the request does not say which way the money goes.
- C181 The scorer's rules count the account's postings since its last debit, not a time window: the traffic books a simulated day in seconds of wall time (G201), so a window on `booked_at` would mean nothing in `make run`.
- C156 A round of the synthetic check is a deposit and a withdrawal against cash clearing, not a transfer (none before step 7). It calls Core's listener for services with its own certificate, from the Gateway's binary.
- C157 (user) The services go into Compose in step 3. The build's part: they share Dex's network namespace, so the stack is one loopback interface: Dex's issuer is `127.0.0.1` and Core's staff listener takes loopback only (D35). Separate hosts: G176.
- C158 (user) Scenarios are clicked in `make run`: what staff do is the console's, what the outside world does (the scheme, a hook host that is down, a synthetic round) is the sandbox page (`devstack/sandbox`), served by `console-dev` with the running stack in hand. The console never links to it and Compose never runs it.
- C159 (user) Core keeps each asset's scale and serves it (`ListAssets`). The copy cannot go stale because a scale never changes: no command sets it, and `core_app` may update `asset_id` and `status` of `assets` only.
- C160 (user) An asset has a scale and nothing else about amounts. No `rounding`: the mode is a parameter of the calculation that makes the amount, so one asset can round interest, tax and fees differently and a pinned version keeps its result. A product's own calculations take it from their block (step 6), tax from the tax provider, a conversion or revaluation from the operation; half even where nothing says otherwise. No `min_unit`: for fiat it is always 1, and a real minimum is a network's (dust, step 8) or a product's (a limit, step 6). The Ledger takes integers and never rounds.
- C161 (user) A payload with an amount names its asset by id and carries neither the scale nor a formatted value: the scale is in `asset.added`, which precedes every amount of the asset, and in `ListAssets`. Two forms of one value in a message can disagree. A file read without the registry (the GL feed) has the scale on each line; a statement is a rendered document and shows decimals.
- C162 (user) One scale per asset, for the record and for every screen: the ISO 4217 exponent for fiat by convention, the native unit for crypto. A shortened display hides money (1 wei as `0.000000`); a channel may shorten what it shows, the system does not. Precision above the scale is an accrual record's, not the asset's.
- C163 (user) A rate is a decimal string with its base and quote asset, in display units (`EUR`, `USD`, `1.0800`: 1 EUR is 1.08 USD), kept as the provider gave it, greater than 0, at most 18 fractional digits. It is never inverted: the other direction divides by it. The caller fixes one amount; the other is computed as an exact rational and rounded once to its asset's scale, by the conversion's mode (C160). Both amounts are integers on the transaction and the rate is recorded beside them, so its text never decides a posting. Rounding leaves no residual: it sits in the position accounts and shows at revaluation.
- C164 (user) The system renders an amount as a plain decimal and the asset's code (`1234567.89 EUR`): a dot, no grouping, no symbol, and input takes the same form. Grouping makes `1.000` ambiguous between staff, and most assets have no symbol. `money.Format` and `money.ParseDecimal` know the scale only; the console adds the code. A locale is the statement renderer's (step 6), from the party.
- D78 Core has `assets`: without it a taken code or a missing asset would be a Ledger call that fails for good and a stuck intent.
- D79 `identifiers.account_id` may be NULL: an IBAN is reserved before its account exists.
- D82 `BootstrapTenant` does not call `CreateEntity` (no service, no checker): it opens `MAIN`'s accounts under its own keys and writes the row.
- D83 No `CreateNumberRange`: the range is part of `CreateEntity` and required. Partner-issued numbers (book D15) are not built.
- D84 Internal accounts are opened by a job, not the command: one intent is one Ledger call, an entity needs one per code and asset.

## Structure and tests

- D1 Roles are created in `compose/initdb`, not goose: roles are cluster objects, the owner must exist before it migrates, and it cannot grant `REPLICATION`. Grants are in the migrations.
- D18 CI starts Postgres with `make up`, not a service container: those take no arguments (`wal_level=logical`) and start before the checkout.
- D19 `make smoke` is CI's test of the binaries as processes: `e2e/` builds the services in-process and runs no `main`, flag, `maintain` or `admin` command. It is `make run` with an end, not a program of its own, so the stack a developer clicks through is the one CI proves. It checks outcomes under the customers' traffic (`devstack/traffic`, a fixed seed), not scenarios: those are tests in `e2e/`. It fails on any error a service logs, so an error that is expected in normal work must not be logged as one.
- D24 `ledgertest`, `coretest`, `gatewaytest` are outside `internal/`, so `e2e/` can import them.
- D25 `e2e/` holds the contract tests between Core and Ledger; Core has no test that fakes the Ledger.
- D31 The console is one package, `console/app`; its handler tests need Core and Ledger, so they are in `e2e/`.
- D41 Tests use the Dex of `make up`.
- D48 (user) River's schema is seven goose files, River's SQL unchanged, one per River version 2 to 8 (version 4 adds an enum value a later one uses, which Postgres refuses in one transaction). `TestRiverSchema` fails after an upgrade that adds a version; `CBS_UPDATE_RIVER=1` rewrites them.
- D69 The relay's test is in `e2e`: it needs Ledger and Core, and runs the binary so the kill is real.
- D72 Webhooks are tested with events the test writes to the broker. The path from posting to webhook is the synthetic round of `make smoke` and of the stack, not `make test`.
- D74 Tables without `tenant_id` first and without row-level security: `tenants`, Core's `staff_roles` with `staff_entities` and the Gateway's `credentials` (each read to find the tenant), and goose's and River's tables.

## Schema and hash form

- S2 The month is derived from the UUIDv7: `transactions` has a CHECK that the id's time is `booked_at`, and a lookup by id adds a 1 ms range on `booked_at`. 12 of 13 partitions are pruned.
- S5 Creating a partition takes `ACCESS EXCLUSIVE` on the parent for an instant; matters for `maintain` under load (step 10).
- R1 Hash chain, canonical form version 1 (ch. 6): `ledger/internal/chain/chain.go` is its specification, `TestGolden` freezes it. For the reviewer: the header hash has no version field of its own; the posting hash starts with the version and covers it.
- R2 Ledger lock order: advisory lock per idempotency key, then one per original of a reversal, then the calendars (D13), then balances `FOR UPDATE` by account id; `accounts` and `open_holds` read only after (D11). Removing any of them fails the race tests.
- R3 Holds: `authorisation` counts in `pending_debit`, `incoming` in `pending_credit`, other kinds in `reserved`; only an authorisation may expire; `block_debits` rejects new holds, raises and captures (Q11 open), but not the sweep hold that `SetAccountConstraints` opens (C173), and `block_credits` does the same for an incoming hold, whose capture is a credit; release is always allowed; `CloseAccount` needs zero booked, pending and reserved. An incoming hold cannot be the sweep hold: it reserves nothing. Which side a capture posts on is the hold's kind, read under the balance lock, so `posting.Post` checks the postings against it; the API only refuses a request that fits neither side.
