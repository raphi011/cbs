# Roadmap

The build in ten steps, each cut into chunks, and where it stands. Every step ends with something that runs end to end. A step is cut into chunks when it is next; a chunk is one change with its tests and its updates of these docs.

The other docs: `decisions.md` says why the code is as it is and holds the rules, `gaps.md` what is missing or untested, `dev.md` the local setup, the tool facts and the benchmark. The design is the book (ch. 1 to 12).

## Now

- Next chunk: M3b. Then M3c and the rest of step 4, cut provisionally below.
- The customer transaction feed (book ch. 8, D17) is planned between steps 4 and 5; its chunks are not cut finely yet.
- L1, L2, L5 and L7 are the user's assumptions (`decisions.md`); L2 changed ch. 9: one verification status per party, so `parties` stays keyed by party.
- The amount review is decided (C50, C57, C159 to C164) and S5 is done; what it leaves for later steps is written into steps 4.2 and 5 to 8. Not confirmed by the user: refusing excess decimal places in the console (C57), and the accrual rules listed as open under step 5.
- Not reviewed by the user: the canonical hash form (R1) and the decisions not marked "(user)". Of step 3, only chunks 1 and 5 had a second agent's review.

| Step | | State |
| --- | --- | --- |
| 1 | Ledger | done |
| 2 | Core with a current account | done |
| 3 | Events, identifiers, the Gateway | done |
| | Book alignment (B1 to B9) | done |
| 4 | Warehouse feed, daily control snapshot, entities per staff and event | next |
| 5 | Savings with interest, clock, simulator | |
| 6 | Feature blocks, product definitions | |
| 7 | Second fiat asset, conversion, transfers across entities | |
| 8 | First crypto asset through a custody port | |
| 9 | Lending and term deposits | |
| 10 | Production readiness for the first tenant | |

## Step 1. Ledger (done)

- Schema with forced row-level security, grants per role, monthly partitions, the publication `ledger_events`.
- `LedgerService`: registry, `PostTransaction`, `ReverseTransaction`, holds, account constraints and closure, `CloseDay`, `VerifyChain`, queries.
- Hash chain with signed roots, personal metadata apart from the transaction so a redaction can delete it, the invariant monitor.
- `ledger serve`, `maintain`, `admin create-tenant`; mutual TLS with an allow-list of caller and operation.
- The state machine against an in-memory model (`make test-prop`), race tests, logical decoding, benchmark B1.

## Step 2. Core with a current account (done)

- Command path: command log, intent, Ledger call, outcome; recovery, stuck intents and their repair queue.
- Staff identity through Dex, roles, read audit, maker-checker.
- Account lifecycle: open, activate on a verified owner, block, limit, manual adjustment, party roles, closure.
- Scheduler on River: day close per calendar, closure completion, failed-job queue.
- Monthly fee, pro rata, four insufficient-funds options.
- Console: accounts, approvals, operations, entities.

## Step 3. Events, identifiers, the Gateway (done)

- [x] 1 Event contract (`events/v1`) and Core's outbox.
- [x] 2 Relay: both publications to the broker, two topics per tenant.
- [x] 3 Webhooks: signed deliveries in order per key, retries, parking, replay.
- [x] 4 Public edge: `WebhookService` for a machine credential with scopes.
- [x] 5 Identifier registry (IBAN, legacy numbers) and asset commands.
- [x] M1 Entity registry: `CreateEntity`, `CopyProduct`, internal accounts per entity and asset.
- [x] 6 Suspense and the simulated rail: Core's listener for services, `gateway simrail`.
- [x] 7 Pre-commit hooks: `SetHookPolicy`, `gateway hooks` with simulated screening.
- [x] 7b A fraud scorer as a second hook (ch. 4): `gateway/internal/fraud` keeps every posting from the restricted topic and scores a payment out by rules over the account's newest ones (`pass_through`, `unusual_amount`); the first answer to a decision key is stored and replayed; `-fraud-shadow` scores without vetoing. Rules only, no model: G206.
- [x] 8 `make demo-gateway`, the synthetic-tenant check, images per binary, the services in Compose (`make stack`).

## Sandbox, between steps 3 and 4 (done)

The scenarios of step 3 clicked in a browser instead of run in a terminal. The console stays a client of Core with staff powers only; what the outside world does (the scheme, the tenant's webhook receiver, a hook host that is down) is a dev-only page that `make run` serves and Compose never runs.

- [x] S1 `make run` starts the hook host (Core with `-hook-url`) and `gateway webhooks`. The sandbox page: payments in and out on the simulated rail with the scheme's answers, settle, a payment's status; the hook host and the Ledger stopped and started; a synthetic round.
- [x] S2 The tenant's side in the sandbox: a receiver at the tenant's endpoint that shows each delivery with its signature checked, the receiver down to force retries and parking (`gateway webhooks -schedule`), parked streams and replay through `gateway admin`. The edge is not used (G179).
- [x] S4 Amounts as decimals in the console: Core keeps each asset's scale and serves `ListAssets`; the console shows `331.23 EUR` and reads decimals. An asset has no `rounding` and no `min_unit` any more (C50, C57, C159, C160; G180 to G182).
- [x] S5 Amounts, the rest that needs no later step: `asset_id` on the events' `Balance` (C161); the sandbox page shows and takes decimals like the console (C164); a golden file for `Format` and `ParseDecimal` over scales 0, 2, 3, 8 and 18, and property tests (`TestProp`): `ParseDecimal(Format(a, s), s)` is `a` for every amount and scale, a decimal with more places than the scale is always refused, `Parse(String(a))` is `a`. Done when: a consumer of `balance.changed` alone can show the balance, and G181's first and last sentence and G184 are gone.
- [x] S6 The customers' traffic (`devstack/traffic`): personas (salaried, daily, dormant, overdrawn, mule), the actions of a day from a seed alone, a runner on the simulated rail with the scheme's answers and a settlement per day. `make run` opens the population's accounts; the sandbox page starts and stops it. What it lacks is G201.
- [x] S3 `ListHookPolicies`, `ListHookDecisions`; the console's hooks page: the policies, a policy asked for and approved, the newest decisions.

## Docs for integrators, between the sandbox and step 4 (done)

- [x] DOC1 The Gateway's edge serves `/docs/` without a credential: the API reference of `cbs.core.v1`, `cbs.gateway.v1` (without the simulated rail), `cbs.ports.v1` and `cbs.events.v1`, generated by `make gen` into `api/gen/openapi.yaml` and rendered by Scalar's vendored bundle; five guides (quickstart, idempotency and errors, webhooks, pre-commit hook, events) on the same Scalar page, whose Go code is regions of `e2e/guides_test.go`, shown on their operations too. Operations grouped by domain, with their auth and scopes; the hook and the event delivery under webhooks (C187, G215). `make run` starts the edge and prints the site (C184 to C186, G179, G212 to G214). Done when: `/docs/` works without a network, the e2e tests fetch it over the real edge, and a broken sample, a removed marker or an RPC renamed without `make gen` fail.

## Book alignment, between the sandbox and step 4

Steps 1 to 3 brought into line with the book as it is after its review. Schema and contract before their callers; the Ledger first, because B3's columns need B2's balance. G187 is not here: the day snapshot is 4.1, its value-date versions and `balance.value_dated_changed` are step 5.

- [x] B1 Normal side (ch. 2). `accounts.normal_side`, set by `OpenAccount`, never changed. A checked debit-normal account rejects a credit that raises booked and leaves it above zero (`credit_exceeds_balance`); its limit bounds debits through `available` as before. Core names the side of the customer account and of every internal account code. The model and the property test learn it. Closes G185.
- [x] B2 Hold kind `incoming` (ch. 2, ch. 3). `balances.pending_credit`; an incoming hold reserves nothing, is not checked against available, never expires, and its capture credits the account (with the sweep, and refused under `block_credits`). `pending_credit` on the Ledger's and Core's balance and on the events' `Balance`; `CloseAccount` needs it zero. Closes G186.
- [x] B3 The publication as declared columns (ch. 5). Every `postings` and `hold_events` row carries the account's stored balances as that row left them; `balances` leaves `ledger_events`, which lists columns per table and publishes inserts only. The relay derives `balance.changed` from those rows. Closes G188 and the last clause of G119.
- [x] B4 Idempotency window, Ledger (ch. 10). `CommandMeta.issued_at` on every command. Refused before anything else: issued longer ago than the window, or further ahead than the allowed skew. `idempotency_keys`, partitioned by day of receipt, holds the key and the `commands` row it answers with; `maintain` drops partitions older than window plus margin. `commands` stays the command log, keyed by its own id, so a key may return after the window. `GetCommand` reads the log.
- [x] B5 Idempotency window, Core and every caller (ch. 10). The same for Core's `CommandMeta` and `command_log`. A Ledger request carries the issue time of its intent; the fixed-key calls (day close, bootstrap) the time of the call. Console, Gateway, devstack, demos and tests send it. Closes G184.
- [x] B6 The Gateway's outbox (ch. 4, ch. 5). `outbox` in `cbs_gateway`, partitioned by day, publication `gateway_events`, role `gateway_relay`, a third source in the relay. The simulated rail writes `payment.received` and `payment.returned` in the transaction that changes the payment; personal fields on the restricted topic only. Left open: the edge command for a third-party plugin's facts, which needs the edge's idempotency (G139). Closes G163's first clause; G189 shrinks to the edge command.
- [x] B7 A signing key per endpoint (ch. 6). `AddEndpoint` makes an Ed25519 key, stores it wrapped and returns the public key; a delivery is signed with its endpoint's key. The wrapping key is a file that stands in for the key management service. Closes G190; G131 shrinks to rotation and the KMS.
- [x] B8 Veto action, divert (ch. 1, ch. 4). `hook_policies.veto_action`: `reject`, or `divert` with the type code that books to screening suspense (C172). A vetoed command under `divert` books the money to the screening suspense account of its asset and entity and opens a suspense item with reason `screening`; the response names the item and the rail shows the payment as in suspense. `ClearSuspenseItem` applies or returns it as today.
- [x] B9 Full freeze (ch. 2). `FreezeAccount` and `UnfreezeAccount` in Core, each with a checker: one Ledger call blocks debits, opens an earmark hold without expiry for the account's free money and sets the sweep flag on it; unfreezing releases the hold and lifts the block (C173). A screening item gets the third resolution, `frozen`: applied to an account that is frozen. A frozen account does not complete closure. Console: the commands and the state. Closes G171.

Tests, beyond one failing-first test per behaviour: the property test with both normal sides and incoming holds; the publication's contract test fails on a column the relay reads that the publication does not list; a replay inside the window answers from the store, one past it is refused, and a dropped key is never executed again (the clock moved over window plus margin, partitions dropped); `payment.received` appears exactly once after a kill between the rail's step and the relay; a delivery verifies with its endpoint's key and not with another's; a diverted payment's full posting set, and the suspense control still balances; a credit to a frozen account is booked and not available.

Done when: G171, G184 to G186, G188 and G190 are gone from `gaps.md`, G189 names only the edge command, and lint, the tests, the three demos and `make stack-check` pass.

## Step 4. Warehouse feed and daily control snapshot (next)

The entity chunks come first, so the feed, the period lock and the control totals are tested with two entities.

- [x] M2 Staff per entity (ch. 9). `staff_roles.all_entities` and `staff_entities (subject, entity_id)`: a subject without the account's entity is refused, lists are filtered. `approvals.entity_id`, so the checker needs the entity too. Tenant-wide commands (`CreateEntity`, `AddAsset`, `SetCalendarDay`, queues without an account) need every entity. Console: the entity on every account and approval, a filter. Closes the first clause of G156.
- [x] M3a Entity on events (ch. 9). `Event.entity_id`: the account's for an event in an account's or a hold's stream, the product's while the account is being opened, the item's for a suspense item, empty for a tenant-wide event. The Ledger's `commands` row carries the entity of the account a rejection is about, for `transaction.rejected`. The simulated rail asks Core once per tenant for the id of its entity, for `payment.received` and `payment.returned`. Closes G156.
- [ ] M3b Entities at the Gateway (ch. 9). `credentials.entities` and `webhook_endpoints.entities` (NULL for all); the Gateway drops what an endpoint may not see, and a transaction over two entities goes to both. Who sees an event without an entity is decided here. The traffic's population in two entities, so `make smoke` runs the filter.
- [ ] M3c Branches (ch. 9). `branches (entity_id, code)`, `accounts.branch_code` with history, `account.branch_changed`.
- [ ] 4.1 Ledger: day snapshots of accounts with activity, booking-date closing balance, control totals per asset and entity, signed control snapshot export. Core: `business_day.closed` with the totals. Tables `account_day_snapshots`, `control_snapshots`.
- [ ] 4.2 Core: the daily GL feed per GL code, asset, entity, branch and business date, naming the entity's functional currency (amounts stay in the asset); complete when every calendar of an asset the entity has accounts in has closed. Period lock per entity with `accounting_period.closed`. Subledger trial balance from snapshots. Tables `gl_feed`, `period_locks`. Each line carries the asset's scale (C161). A command that changes an entity's name and functional currency (G153).
- [ ] 4.3 Reference warehouse (`cbs_warehouse`): raw event table, balance views, the daily comparison, break events. Table `reconciliation_breaks` in Core. `SuspenseControl` gets its schedule here (G160).
- [ ] 4.4 Break repair queue in the console; the console in the Compose stack (G176); what the step lets a customer do, in the traffic of `make smoke`.

4.1 to 4.4 are provisional: cut them again when M3 is done.

Tests: an event dropped or duplicated on purpose is a break the next day. Replay from the broker rebuilds the warehouse to the same totals. The authorisation matrix of step 2 runs per entity. An endpoint limited to one entity receives nothing of the other. Feed and control totals of two entities each balance.

Done when: a day close in Compose produces a signed snapshot and a passing comparison; an injected fault produces a break that is closed through the console; the day's feed has both entities.

## Customer transaction feed, between steps 4 and 5

The app's list of pending and booked lines (ch. 8). The feed is a channel-side read model, not part of the core: like the reference warehouse of 4.3, it is a reference implementation that shows the core's contracts are enough. It comes after step 4 because its daily check compares against the day snapshots of 4.1. F1 to F4 are provisional: cut them again when step 4 is done.

- [ ] F1 Redaction (ch. 6). A Core command with maker-checker and an order reference; the Ledger deletes the field through `ledger_redaction` and keeps its hash; `transaction.metadata_redacted` on both topics, naming transaction and field. Closes G192.
- [ ] F2 The query API for a channel (ch. 7). `ListHolds` in Core; a minimum sequence on `ListTransactions` and `GetBalance`, served from the Ledger's primary; personal fields for a service that acts on behalf of a party with a role on the account, and for staff with a need-to-know role, each read in `read_audit`. Closes G191, G193. The acting party it introduces is what signing needs (ch. 9, G209): the rule is kept already (C183); cut asking for signatures as its own chunk here, with the acting party on a customer's command, a command short of signatures waiting as an approval, and the traffic's shop paying with two signers.
- [ ] F3 A simulated card processor in the Gateway, beside the simulated rail. An authorisation is a hold whose external reference is the authorisation id, plus `card.authorised` (merchant, category code, terminal amount and currency) through the Gateway's outbox. Clearing captures the hold with the merchant as metadata: more or less than authorised, in parts, after expiry, and without an authorisation. The sandbox page drives it, and the traffic's personas pay by card.
- [ ] F4 The reference feed (`feed/`, database `cbs_feed`, its own depguard rule): consumes the restricted topic, joins `card.authorised` by hold, keys lines by account and sequence or by hold id, repairs a gap from the query API, rebuilds an account from it, answers a list after a given sequence, and applies a redaction. An enrichment stub keyed by merchant id. The daily check against the closing snapshot of 4.1. The sandbox page shows the customer's list. Closes G194.

Tests: every card case of ch. 8 ends in the expected lines, with the pending line replaced by the booked one through the hold id. An event dropped on purpose is repaired from the query API before the next read; a duplicate changes nothing; a rebuild from the query API gives the same lines as the events did. A redaction erases the field in the feed. A party without a role on the account sees nothing; Core refuses the query too.

Done when: in `make run`, a card payment shows as pending with its merchant, becomes booked at clearing without a second line, and a feed rebuilt from scratch matches the live one.

## Step 5. Savings with interest, clock, simulator

Second hand-written product. Value-date snapshots, re-versioned on back-valued postings, and `balance.value_dated_changed` with the earliest affected date. Daily accrual per account and date, unrounded; one aggregated posting per product, asset and day. Capitalisation with flat-rate withholding in the same transaction. Recalculation with correction records (ch. 2). The daily accrual control. A clock per tenant outside production. The simulator: Core and Ledger in one process, an in-process transport with injected faults, a seeded schedule.

Packages `core/internal/interest`, `products/savings`, `tax` (provider port, flat-rate default), `sim/`. Tables `accrual_records` (append-only, own topic), `accrual_corrections`, `capitalisations`, `reference_rates`; value-date columns and versions on `account_day_snapshots`.

Tests: accrual golden files reviewed by finance; a second implementation with `math/big.Rat` in a test-only package; the clock across month ends, leap days, holidays, daylight-saving changes; postings in order and out of order end in the same balances and accruals; the simulator replays any failure from its seed. A rounding function in `platform/money` (multiply, divide, round by a mode), taken out of `currentaccount.Fee`: a golden file per mode with ties and negative amounts, and a property test against `big.Rat` that the result is within half a unit.

Done when: twelve months of accrual run in seconds, and open accruals equal the interest payable balance on every simulated day.

Open: whether the simulator takes its schedule from `devstack/traffic` (the same seed, the tenant's clock in place of the runner's waits): proposed, not confirmed by the user. Q7 the simulator runs on a real Postgres, so `testing/synctest` cannot make it fully deterministic. How much determinism is enough, or an in-memory store? Proposed in the amount review, not confirmed by the user: accruals stored at the asset's scale plus 6 digits, each day rounded half even to that; the aggregated posting of a day is `round(total so far)` minus what was posted, so no residual account, and the control compares against the rounded sum; at closure a remainder below one unit goes to interest expense; parts that must sum to a whole are allocated by largest remainder.

## Step 6. Feature blocks and the product definition format

Extract the block interface (on open, before posting, after posting, on schedule, on close) from the two products. Blocks: interest, fees, limits with velocity counters, overdraft, dormancy with the unclaimed-funds transfer, statement cycle, seizure with the protected-account reserve (`seizure.*`, console, maker-checker). Product retirement and bulk migration as a resumable job with a dry run. Definitions as versioned, effective-dated documents, block parameters as Protobuf messages. Account overrides within bounds. Maker-checker and history on configuration. Block versions pinned per account. A product names its entity; limits across a party's accounts stop at the entity unless the definition says group.

Tests: both products, as definitions, pass their golden files unchanged. A new block version does not change a past or in-flight period. The rounding mode of the fee and of interest is a block parameter (C160): another mode is another version and changes no past period. A statement shows decimals in the party's locale (C164).

Done when: a third product variant is created through the admin API without a deploy, simulated, approved and opened. Book D3 is then decided.

Open: Q8 rule expressions: a library or an own evaluator. Q11 a capture on an account with `block_debits` (seizure payout, card settlement after a block). Party-level limits across accounts are not designed in the book.

## Step 7. Second fiat asset, conversion, transfers across entities

Multi-currency container. Asset delisting. Conversion as one transaction of four postings through position accounts. Rate provider port with a conformance kit. `conversion.executed`. Revaluation on command.

- M4 Transfers and intercompany legs (ch. 9). `Transfer` between two customer accounts; across entities Core adds the legs: debit the payer, credit `ic_payable` to B in A, debit `ic_receivable` from A in B, credit the payee. `internal_accounts.counterparty_entity_id`; `CreateEntity` opens the pairs with every entity and asset, with a type-code allow-list at the Ledger. The maker needs the debited account's entity only. `INTERCOMPANY_SETTLEMENT` reduces both sides. No conversion across entities. Needs L3, L4.
- M5 Intercompany reconciliation after the day close, per pair and asset, from step 4's snapshots; a difference is a break and `intercompany.break_detected`.

Tests: a cross-entity transfer asserts all four postings and that each entity and asset nets to zero; without the legs the Ledger answers `unbalanced`; its reversal restores both pairs. A direct posting to one side of a pair is refused; one forced in by adjustment is a break the next day. Conversion (C163): golden files for EUR to USD, JPY and KWD and back, with either amount fixed; a property test that the computed amount equals a `big.Rat` reference rounded once, and that both assets balance. Revaluation posts the difference to the last revalued amount, rounded half even in the functional currency.

Done when: a conversion posts atomically with rate and source recorded, both assets balance, and a second rate provider passes the kit and replaces the first by configuration. A cross-entity transfer posts atomically and the intercompany reconciliation passes and detects an injected difference.

## Step 8. First crypto asset through a custody port

`pending_credit`. Asset-network configuration, with the minimum amount (C160). Deposit detected, booked after N confirmations. Withdrawal as hold, broadcast, capture or release. Network fee in another asset. Custody-mirror accounts per asset, network and wallet. Custody reconciliation with breaks. Deposit addresses in the identifier registry. Reorganisation as reversal. Custody port with a conformance kit and a misbehaving simulator.

Done when: a deposit and a withdrawal run on a test network, and the custody reconciliation passes and detects an injected mismatch.

Open: Q9 which test network and which custody simulator or sandbox.

## Step 9. Lending and term deposits

Component accounts per loan (book D14). Versioned schedules. Allocation order as a product parameter. A back-valued repayment reruns allocation. Settlement quote, early repayment, arrears, penalty interest, rescheduling, charge-off. Term deposits: debit restriction, maturity instruction, renewal, early withdrawal with penalty, notice accounts.

Tests: schedule golden files per repayment type. On-time and back-valued repayments end in the same component balances. Components always sum to the contract's outstanding amount.

Done when: a loan runs from disbursement to settlement, and a term deposit to renewal, in the simulator across a year end.

## Step 10. Production readiness for the first tenant

Load and soak test on year-three data with accrual and day close running. Partition lifecycle, archive tier, executed retention. Hot-account aggregation if B1 and the load test require it. Restore and failover drills with verification. Threat model and external penetration test. Two migration rehearsals through the command API. Runbooks exercised. Tenant operations: quotas, release rings, sandbox, offboarding export. Mixed-version upgrade tests. Break-glass access with `access.break_glass_used`.

- M6 One migration rehearsal adds a second entity to a tenant with year-three data; the load test runs cross-entity transfers; the offboarding export can be cut per entity. One tenant or two is recorded per group at onboarding, after L1 to L8.

Done when: the capacity targets in ch. 10 are measured, and each drill has a retained evidence pack.

Open, each decided with the user: Q3 hot accounts, book D16 (every account is synchronous today; B1 shows how soon it matters). Q4 pruning `commands`: the idempotency window and how a late replay past it is rejected. Q10 orchestrator and deploy tooling, production broker, telemetry backend, KMS or HSM, write-once and archive storage, secrets manager, load-test tool. The book's legal statements (seizure, allocation order, unclaimed funds, outsourcing) need review before the code that depends on them: steps 6 and 9 for product rules, here for the rest.
