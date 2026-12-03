# Pluggable Core Banking System: High-Level Design

Dec 2, 2026 · @Raphael

## Summary

The core is a multi-asset double-entry ledger plus account and product lifecycle. Everything else plugs in through a small set of contracts.

- **Scope:** the core owns money movement on the books, account state, product terms, interest, fees and limits. Channels, KYC, payment rails, cards, custody, screening and reporting stay outside.
- **Services:** three deployables: Ledger, Core (accounts and products), Integration Gateway. Each is a modular monolith.
- **Assets:** every amount is an integer in the asset's smallest unit plus an asset id. EUR, JPY, BTC and USDC are rows in an asset registry, not code paths.
- **Configuration:** products are versioned, effective-dated data composed from feature blocks. New behaviour is a new block in code, not a scripting language.
- **Events:** each service writes facts to a transactional outbox. A stable, versioned public event contract is the main integration surface.

This is a position paper written from general knowledge of the domain. No vendor documentation or regulation was checked for it.

## Scope: what is core and what is not

The test for "core": it changes a balance, or it decides whether a balance may change. Everything that only reacts to, originates or reports on those changes is a plugin.

| Capability | In core? | Reason |
| --- | --- | --- |
| Ledger: postings, balances, holds | Yes | The system of record for money |
| Account lifecycle: open, block, dormant, close | Yes | Decides whether a posting is allowed |
| Product catalogue and contract terms | Yes | Defines how an account behaves |
| Interest accrual, fees, repayment schedules | Yes | Generates postings from terms |
| Limits, overdraft, available-balance check | Yes | Must be atomic with the posting |
| Business calendar, value dating, day close | Yes | Interest and cut-offs depend on it |
| Subledger to GL mapping | Yes | Mapping rules only; the GL itself is outside |
| Party reference (id and role on account) | Reference only | Customer master lives elsewhere |
| Customer master, KYC, onboarding | No | Different lifecycle, heavy PII |
| Payment rails (SEPA, SWIFT, instant, cards) | No | Each rail is an adapter that issues holds and postings |
| FX pricing and rate sources | No | Core records the rate used, a provider supplies it |
| Crypto custody, wallets, chain access | No | A rail plus a custody provider |
| Sanctions, AML, fraud screening | No | Veto hook before posting, monitoring from events |
| General ledger, finance ERP | No | Consumes the GL feed |
| Statements, notifications, documents | No | Event consumers |
| Regulatory and management reporting | No | Built in the warehouse from events |
| Loan origination, credit decisioning, collections workflow | No | Core services the loan once it exists |
| Channels, customer IAM | No | Clients of the command API |

**Borderline calls, decided.** The rule used: a calculation is in the core only if its result must post in the same transaction as the event that triggers it.

| Capability | Decision | Why |
| --- | --- | --- |
| Loan servicing | In | Schedules, interest and arrears generate postings from terms, the same engine deposits use |
| Loan origination | Out | Workflow and decisioning; no balance exists until disbursement. It ends with two commands: open loan account, disburse |
| Tax withholding | Posting in, calculation behind a provider port | The customer must receive net interest atomically, but exemptions span a person's accounts and are jurisdiction law. Core ships a flat-rate default |
| Party roles on accounts | In | Owner, joint holder, signatory, beneficiary. Seizures, statements and authorisation all need them. Names and addresses stay out |
| Velocity and spending limits | In | A limit that can be bypassed by a race is not a limit; it must veto in the posting path |
| Card and merchant-level limits | Out | Card processor knows merchant category and channel; it asks the core for a hold |
| Standing orders, scheduled payments | Out | They originate payments, so they belong to the payments plugin. Product-defined sweeps between a customer's own accounts are in |
| Statements | Period cut in, rendering out | Core fixes which postings belong to a statement; a plugin produces the document |
| Transaction list for apps | In, as a query API | It is the ledger's data. A separate read model is added later, not first |
| Seizures and protected balances | Mechanism in, order intake out | Reserving money is core; receiving and tracking court orders is case management |

## Service cut: three deployables

Three services, split where the change rate, failure mode and trust level differ. Not by entity.

&#91;embedded content: service architecture · 3 services, 4 plugin groups\]

Ledger is the only service that touches money and it calls nobody. Rail and custody adapters send commands back to Core through the same command API channels use.

| Service | Owns | Why it is separate |
| --- | --- | --- |
| Ledger | Assets, ledger accounts, transactions, postings, holds, balances | Strictest correctness, smallest API, changes rarely, write-heavy hot path, natural audit boundary |
| Core | Account lifecycle, product catalogue, contract engine, interest and fees, limits, scheduler, GL mapping | Changes weekly with product work; all business rules live here |
| Integration Gateway | Outbox relay to the broker, webhooks, adapter hosting (rails, custody, rates, screening), public API edge | All third-party I/O; a slow provider must not stall posting; different security posture |

Rules that keep the cut honest:

- Each service has its own database. No cross-service table access.
- Core calls Ledger synchronously. Ledger calls nobody.
- Ledger knows nothing about products. Core sets constraints on the account (limit, restrictions) or passes them with a command, for example "reject if available balance drops below -500.00".
- Core never stores balances. It reads them from Ledger and may cache them.
- Inside Core, modules (accounts, products, interest, lending, scheduler) talk through in-process interfaces and own their tables. That makes a later split a deployment change, not a rewrite.

Starting with two services (Ledger, plus everything else) is defensible. The gateway earns its own process as soon as the first real rail or custody provider arrives, because provider outages and retries then need isolation.

Candidates for a fourth service later, only when load or team size forces it: lending, the scheduler, and a read-model service for balance and transaction queries.

## Ledger model

Five entities: asset, ledger account, transaction, posting, hold. A transaction is an atomic set of postings; a posting debits or credits one account in that account's asset.

Invariants the ledger enforces and nothing can configure away:

1. Per transaction and per asset, debits equal credits.
2. Postings are immutable. A correction is a reversing transaction that references the original.
3. Each transaction carries a caller-supplied idempotency key, unique per tenant. A replay returns the original result.
4. Balance constraints are checked in the same database transaction as the posting.
5. Each account has a gapless sequence number per posting, so any balance can be recomputed and proven.

Other decisions:

- **One account type.** Customer accounts and internal accounts (nostro, suspense, fee income, FX position, custody mirror) are the same thing with different flags. No special path for internal money.
- **Several balances per account.** Booked, pending debit, reserved, pending credit. Available = booked - pending debit - reserved + limit. All updated atomically with postings and also derivable from them.
- **Two-phase movement.** Hold, then capture or release. Authorisation holds expire; seizure and earmark holds do not. Cards, outgoing payments and crypto withdrawals all use it.
- **Two times on every posting.** Booking time (system clock) and value date (business). Back-valued postings are allowed and emit an event so Core can recompute interest.
- **Opaque metadata.** Transaction type code, external references, correlation id. The ledger stores it and does not interpret it, but every field has a declared type and data classification.
- **Storage.** PostgreSQL to start: one transaction inserts postings and updates balance rows. A purpose-built ledger database is an option if sustained throughput needs exceed what one primary handles.

## Balances, day close and interest accrual

The ledger stores four numbers per account and derives the rest. End-of-day balances are per-account snapshots cut at a sequence number, and accrual is a daily per-account job that reads them.

**Balance types.**

| Balance | Definition | Held in | Used for |
| --- | --- | --- | --- |
| Booked | Sum of all posted entries | Ledger, stored | The legal balance; statements |
| Pending debits | Sum of open authorisation holds and outgoing payments in flight | Ledger, stored | Available calculation |
| Reserved | Sum of open holds of kind earmark, seizure or collateral | Ledger, stored | Available calculation; shown to the customer with a reason |
| Pending credits | Incoming funds detected but not booked, for example unconfirmed crypto deposits | Ledger, stored | Display only; never spendable |
| Limit | Overdraft or credit line | Ledger, set by Core | Available calculation. A parameter, not a balance |
| Available | Booked - pending debits - reserved + limit | Ledger, derived | Checked atomically on every debit |
| Value-dated | Sum of entries with value date on or before day D | Ledger, daily snapshot | Interest |
| Closing (end of day) | Booked balance at the calendar's cut-off for day D | Ledger, daily snapshot | Statements, GL, reporting |
| Accrued interest | Earned or owed but not yet posted to the account | Core | Payoff and closing figures; never spendable |
| Average and minimum | Computed over daily snapshots for a period | Core, derived | Fee waivers, rate tiers |

**Day close.**

- A business date belongs to a calendar, and a calendar belongs to an asset or tenant. EUR follows a banking calendar with a cut-off time. A crypto asset closes every day at 00:00 UTC with no holidays.
- Core owns calendars and sends the ledger a close-day command per calendar. Nothing stops at cut-off. Per account, the ledger records the last sequence number of day D and assigns later postings to the next business date.
- Snapshot rows are written only for accounts with activity that day. Others carry the previous row forward.
- Each snapshot holds two closing balances: by booking date and by value date. They differ when a posting's value date is not its booking date, for example weekend card settlement.
- `business_day.closed` is emitted by Core per calendar, carrying the ledger's control totals per asset. The warehouse reconciles against it.

**Back-valued postings after close.** The booking-date snapshot for a closed day never changes; the posting belongs to today. The value-date snapshots from the value date forward are re-versioned, with old versions kept. The ledger emits `balance.value_dated_changed` with the earliest affected date.

**Interest accrual.**

```latex
accrual_D = balance_D \times rate_D \times \frac{days}{basis}
```

- One job per account per business date, run after that account's calendar closes. Idempotent on account and date; missed days are caught up in order.
- Inputs: value-dated closing balance, the rate from the pinned product version (fixed, tiered, or reference rate plus margin), and the day-count convention, for example actual/365 or 30/360. All are configuration.
- Each day is computed with that day's balance and rate. Tier changes, rate changes and negative rates need no special case.
- Accruals are kept unrounded at higher precision than the asset scale. Example: 10,000.00 EUR at 2.00% actual/365 accrues 0.547945 per day and capitalises 16.44 after 30 days.

**Where accruals are booked.**

1. Core keeps one accrual record per account per day. This is the detail and the audit trail.
2. The ledger gets one aggregated posting per product, asset and day between interest expense and interest payable. This puts the cost in the right accounting period without doubling ledger volume.
3. At capitalisation, one transaction per account moves the rounded amount from interest payable to the customer, with the tax withholding posting in the same transaction. The rounding remainder carries into the next period.
4. A daily control checks that the sum of open accrual records equals the interest payable balance.

Loans and overdrafts mirror this with interest receivable, and the customer is debited at capitalisation.

**Recalculation.** On `balance.value_dated_changed`, Core recomputes accruals from the affected date and writes correction records that reference the originals. If the period was already capitalised, the difference is posted to the customer as an adjustment with a reference to the original.

## Holds, seizures, limits and protected accounts

Four different mechanisms restrict what a customer can spend. The ledger offers three small primitives; Core's feature blocks combine them into the legal behaviour.

**Ledger primitives.**

1. **Hold.** Reserves an amount on one account. Fields: kind (authorisation, earmark, seizure, collateral), amount, optional expiry, rank, reason, external reference, creator. Operations: create, adjust, capture in part or in full, release. Creating or raising a hold is checked against available balance like a debit.
2. **Account restrictions.** Flags: block debits, block credits, and "sweep credits into hold H".
3. **Limit.** A floor on available balance.

The sweep flag exists for one reason. Without it, a credit is spendable for the instant between posting and Core raising the reserve. With it, incoming money is locked in the same transaction and Core then releases what the customer is entitled to. The failure mode is money locked too long, never money gone.

**How each restriction is built.**

| Restriction | Example | Built from |
| --- | --- | --- |
| Authorisation hold | Card payment, outgoing transfer in flight | Hold with expiry; captured or released by the rail adapter |
| Balance limit | Overdraft line | Ledger limit |
| Velocity limit | 1,000 per day at ATMs, 5,000 per month outgoing | Counters in Core's limits block, checked and incremented in the same Core transaction that records the intent; compensated if the ledger rejects |
| Seizure for an amount | Court garnishment for 5,000 | Seizure order in Core plus one seizure hold with no expiry, plus the sweep flag |
| Full freeze | Sanctions hit, suspected fraud | Block debits and block credits; no payout |
| Insolvency or death | Administrator or heirs take control | Block debits, then change of party roles |
| Protected allowance | German seizure-protected account | Seizure block with a monthly allowance, described below |

**Seizure orders.**

- An order names a debtor, not an account. A legal-orders plugin receives it, finds the debtor's accounts through party roles, and sends one `register seizure` command per account. Spreading one claim over several accounts is the plugin's job.
- Core stores per account: creditor, claim amount, remaining amount, authority reference, document hash, time of service, rank, status.
- Several creditors on one account are ranked by time of service. There is one seizure hold per account; payout serves rank 1 until satisfied, then rank 2.
- A claim can exceed the balance. The order stays active and catches future credits through the sweep flag until the remaining amount is zero or the order is lifted.
- Authorisation holds that existed before the order keep priority, because those payments are already committed.
- Payout is a normal transaction: capture from the seizure hold, credit the creditor through a payment rail, after the waiting period the jurisdiction sets.
- Joint accounts follow jurisdiction rules about whose share is attachable. That is a parameter of the seizure block, not ledger logic.
- Registering, changing and lifting an order needs maker-checker. Events: `seizure.registered`, `seizure.reserve_changed`, `seizure.paid_out`, `seizure.lifted`.

**Protected accounts (German P-Konto as the worked case).** This is not a spending limit. It is a guaranteed disposable amount per calendar month that seizures cannot touch. The seizure block keeps the reserve at:

```latex
reserve = \min(remaining\ claim,\ \max(0,\ booked - remaining\ allowance))
```

It recomputes on every credit, at month start, and when the allowance changes. Spending lowers booked balance and remaining allowance by the same amount, so the reserve does not move.

Illustrative month, allowance 1,500, claim 5,000:

| Step | Booked | Remaining allowance | Seizure hold | Available |
| --- | --- | --- | --- | --- |
| Month start | 400 | 1,500 | 0 | 400 |
| Salary 2,300 arrives, swept into hold | 2,700 | 1,500 | 2,300 | 400 |
| Core recomputes, releases 1,100 | 2,700 | 1,500 | 1,200 | 1,500 |
| Customer spends 600 | 2,100 | 900 | 1,200 | 900 |
| Payout of 1,200 to creditor | 900 | 900 | 0 | 900 |

After payout the remaining claim is 3,800 and the order stays active.

- The allowance amount, its increases for dependants, the carry-over of unused allowance into later months and the payout waiting period are reference data and block parameters. They change by law, so none is hard-coded.
- The protection flag and any court-certified higher allowance are set by a back-office command with a document reference.
- The customer app shows available balance from the ledger plus the reason for the reserve.

The German rules here are from memory and need review by someone who knows the current law before anything is built on them.

## Multi-asset: fiat, crypto and beyond

There is no "currency" field anywhere. There is an asset id, and fiat is one asset class among several.

**Asset registry.** One row per asset: id, code, class (fiat, crypto, security, points), scale, rounding rule, minimum transferable unit, calendar, status. Adding an asset is a data change, not a deploy.

**Amount representation.** An integer count of the smallest unit, plus the asset id. Scale comes from the registry: EUR 2, JPY 0, BTC 8, ETH 18. A signed 64-bit integer holds only about 9.2 ETH at 18 decimals, so amounts are 128-bit integers or arbitrary-precision decimals in storage and strings in APIs. No floats anywhere.

**One asset per ledger account.** A customer-facing "multi-currency account" is a Core-level container holding one ledger account per asset. The ledger stays simple and invariant 1 holds per asset.

**Conversion.** An FX or crypto trade is one transaction with four postings through per-asset position accounts:

| Account | Asset | Debit | Credit |
| --- | --- | --- | --- |
| Customer EUR | EUR | 1,000.00 |  |
| FX position EUR | EUR |  | 1,000.00 |
| FX position USD | USD | 1,080.00 |  |
| Customer USD | USD |  | 1,080.00 |

The figures are illustrative. The rate and its source are recorded on the transaction; a rate provider plugin supplies them. Position account balances are the bank's open exposure. Revaluation is a periodic posting, driven from outside the ledger.

**Crypto.** The ledger records claims, not chain state. A chain is a payment rail and a custodian is a provider.

- Customer balances live in the ledger. Keys live with the custody provider, in omnibus or segregated wallets.
- One internal custody-mirror account per wallet. A reconciliation job compares it to the custodian or chain balance and raises a break event on mismatch.
- Deposit: pending credit on detection, booked after N confirmations, N configured per asset.
- Withdrawal: hold, broadcast, capture on confirmation, release on failure.
- Network fees are a separate posting and may be in a different asset, for example ETH gas on a USDC transfer.
- A chain reorganisation is handled as a reversal.
- The same token on several networks is one asset with several rails, as set out below.

**The same cryptocurrency on different networks.** Yes, this needs explicit handling. The model separates the asset (what the customer is owed) from the network (how it moves).

| Case | Example | Treatment |
| --- | --- | --- |
| One issuer, native on several networks | USDC on Ethereum and Solana | One asset. The issuer redeems either at par, so the customer's claim is the same |
| Bridged or wrapped version | Wrapped BTC, a bridged stablecoin | Separate asset. It is a claim on a bridge or wrapper with its own failure risk |
| Second transport layer for the same asset | BTC on-chain and over Lightning | One asset, two rails |

How it works in the books:

- Customer ledger accounts are per asset and carry no network.
- Custody-mirror accounts are per asset, network and wallet. Their sum equals what the bank holds; customer balances are what it owes.
- A deposit or withdrawal names its network. Network, address and chain transaction id are metadata on the ledger transaction.
- Each asset-network pair has its own configuration: enabled or disabled, confirmation depth, minimum amount, withdrawal fee, fee asset.

What this creates, and how each is handled:

- **Inventory drift.** Customers deposit on a cheap network and withdraw on another, so one network runs dry while the total still matches. Treasury rebalances with a transaction between two custody-mirror accounts through an in-transit account; the cost posts to expense.
- **Withdrawal availability per network.** This is a liquidity check by the custody adapter, not a balance check on the customer. The customer's hold succeeds; the adapter queues or rejects if the network's inventory is short.
- **Gas inventory.** Moving a token needs the network's native coin. The bank holds its own accounts in those assets and posts network fees from them.
- **A network halts or an issuer freezes one chain.** Disable that asset-network pair. Customer balances are untouched; other rails keep working.
- **Fungibility breaks for good**, for example a bridge failure. Because assets are data, the affected holdings are moved by a migration transaction into a new, separate asset.
- **Deposits on an unsupported network.** The adapter books them to a suspense account for manual handling; they never reach a customer account automatically.
- **Reconciliation** runs per asset, network and wallet.

**What varies per asset is configuration:** rounding, interest eligibility, day-count convention, cut-off calendar (crypto runs 24/7 with no banking holidays), confirmation depth, transfer minimums.

**Interest and fees.** Accruals are kept at higher precision than the asset scale and rounded only when posted.

**Valuation.** Converting balances to a reporting currency is a read-side concern. Postings never store an equivalent value, except the rate snapshot on a conversion.

## Configurability

"Everything configurable" is the wrong goal. The goal is five layers, each with a clear owner, and a hard line where configuration ends and code begins.

| Layer | What it holds | Changed by | Form |
| --- | --- | --- | --- |
| 1. Reference data | Assets, calendars, GL chart, transaction type codes, tenants | Operations | Tables behind an admin API |
| 2. Product definitions | Which feature blocks a product uses and their parameters | Product managers | Versioned, effective-dated documents with a schema |
| 3. Account overrides | Negotiated rate, custom limit, fee waiver | Relationship staff | Values within bounds the product sets |
| 4. Rule expressions | Tiering, waiver conditions, eligibility | Product managers | A small non-Turing-complete expression language over a fixed context |
| 5. Feature blocks | New behaviour: a new interest method, a new repayment type | Engineers | Code implementing the block interface |

**Feature blocks.** A product is a composition of blocks: interest, fees, limits, overdraft, term and schedule, dormancy, statement cycle. Each block has a parameter schema and implements a fixed set of hooks: on open, before posting, after posting, on schedule, on close. A hook returns posting instructions and state changes; it never writes to the ledger directly.

**Posting rules are also data.** A transaction type code maps to which internal accounts and GL codes are hit. Charging a fee to a different income account is a configuration change.

**Properties every configuration item has:**

- Versioned and effective-dated. An account pins a product version; moving it to a new version is an explicit, audited operation.
- Schema-validated at write time.
- Maker-checker approval before activation.
- Simulatable. A product version can be run against a test ledger with an injected clock, for example 12 months of accrual in seconds, before it goes live.
- API-first, so configuration can live in git and be promoted between environments.

**Not configurable:** the ledger invariants, the event envelope, idempotency.

**On scripting.** Some modern cores let banks write each product as code in a sandbox. It is the most flexible option and moves most of the complexity to the bank. Start with blocks and parameters. Add sandboxed scripting only if three or more real products cannot be expressed with them.

## Pluggability

A plugin is an out-of-process component that talks to the core through one of four contracts. No plugin gets database access or runs inside the Ledger or Core process. First-party adapters run inside the Gateway; third-party plugins run outside it and connect over the network.

| Contract | Direction | Guarantee | Used for |
| --- | --- | --- | --- |
| Command API | Plugin to core | Synchronous, idempotent, versioned | Opening accounts, holds, postings; the same API channels use |
| Events | Core to plugin | Asynchronous, at-least-once, ordered per account | Notifications, statements, GL, reporting, AML monitoring |
| Pre-commit hooks | Core to plugin | Synchronous, bounded timeout, can veto | Sanctions screening, fraud scoring, external limit checks |
| Provider ports | Core to plugin | Synchronous or callback, per-port interface | Rate provider, custody provider, party lookup, document store |

**Payment rails are plugins that combine these.** A SEPA or card adapter owns its message formats and its own state machine, and drives the core with hold, capture, release and post commands. The core has no knowledge of any rail.

**Pre-commit hooks are the dangerous contract.** Each one adds latency and an availability dependency to the posting path. Keep them few. Every hook declares a timeout and a fail-open or fail-closed policy per transaction type, and every decision is stored with the transaction.

**Each port ships with a conformance test kit.** A provider implementation passes the kit before it is enabled. That is what makes a second custody provider or rate source a replacement and not a project.

**First-party extension is different.** Product feature blocks run in-process inside Core and are written by the core team. They are extension points for behaviour, not for integration.

## Events

Events are business facts in the past tense, published as a stable public contract. They are not a dump of internal table changes.

**Catalogue.**

| Domain | Events | Emitted by |
| --- | --- | --- |
| Ledger | `transaction.posted`, `transaction.reversed`, `transaction.rejected`, `hold.created`, `hold.captured`, `hold.released`, `hold.expired`, `balance.changed`, `balance.value_dated_changed` | Ledger |
| Account | `account.opened`, `account.activated`, `account.blocked`, `account.unblocked`, `account.dormant`, `account.closed`, `account.terms_changed`, `account.product_migrated`, `account.party_role_changed`, `account.closure_started`, `account.unclaimed_transferred`, `account.migrated_in` | Core |
| Interest and fees | `interest.accrued`, `interest.capitalised`, `fee.charged`, `fee.waived`, `tax.withheld`, `fee.reversed` | Core |
| Limits | `limit.changed`, `limit.breached`, `overdraft.entered`, `overdraft.exited` | Core |
| Lending | `loan.disbursed`, `instalment.due`, `instalment.paid`, `instalment.overdue`, `loan.rescheduled`, `loan.settled`, `loan.written_off`, `loan.recovery_received` | Core |
| Conversion | `conversion.executed` with both legs, rate and rate source | Core |
| Configuration | `product.version_published`, `product.retired`, `asset.added`, `asset.status_changed`, `reference_rate.changed`, `config.change_approved` | Core |
| Operations | `business_day.closed`, `reconciliation.break_detected`, `reconciliation.break_resolved`, `command.intent_stuck`, `suspense.item_opened`, `suspense.item_cleared` | Core |
| Rails and custody | `deposit.detected`, `deposit.confirmed`, `withdrawal.broadcast`, `withdrawal.confirmed`, `withdrawal.failed`, `payment.received`, `payment.returned`, `payment.recall_requested`, `chargeback.received` | Gateway adapters |
| Compliance | `screening.decision_recorded`, `access.sensitive_read`, `access.break_glass_used` | Core, Gateway |
| Seizures | `seizure.registered`, `seizure.reserve_changed`, `seizure.paid_out`, `seizure.lifted` | Core |
| Statements | `statement.period_closed`, `statement.issued` | Core for the period cut; the statement service for the issue |
| Accounting | `accounting_period.closed`, `accounting_period.reopened`, `revaluation.posted` | Core |
| Tenancy | `tenant.onboarded`, `tenant.suspended`, `tenant.offboarded` | Core |

**Design rules.**

- `transaction.posted` carries all its postings and the resulting balances. There is no per-posting event, so a consumer never sees half a transaction.
- `transaction.rejected` carries the reason: insufficient funds, blocked account, restriction. A hook veto is decided in Core before the ledger is called and is published as a screening decision.
- `interest.accrued` fires per account per day and dominates volume. It goes on its own topic so consumers opt in.
- Events carry enough state to be useful alone. A consumer should not need to call back for the balance.
- No customer-master data in payloads. Consumers that need a customer's name resolve the party id against the customer master. Payment data on a transaction, such as counterparty name and reference text, is classified as personal data and published only on topics with restricted consumers.

**Envelope.** Event id, type, schema version, tenant, aggregate id, per-aggregate sequence, occurred-at, booking time and value date where relevant, correlation id, causation id, actor. The CloudEvents format fits.

**Delivery.**

- Every event is committed in the same database transaction as the state change it describes. A relay tails the database's write-ahead log and publishes to the broker; it does not poll tables.
- Partitioned by account id, so order holds per account. There is no global order.
- At-least-once. Consumers deduplicate on event id.
- Schemas live in a registry. Only backward-compatible changes within a version; a breaking change is a new type version published in parallel.
- Replay comes from the broker's long-term storage or an event archive in object storage, never from the outbox. Any consumer can be replayed from a chosen point.
- External plugins that cannot consume the broker get signed webhooks with retries from the gateway.

**Keeping the outbox small.** Most events never touch an outbox table, because the data they describe is already an append-only log.

| Source | Volume driver | How it is published |
| --- | --- | --- |
| Ledger transactions and holds | Customer activity | Straight from the transactions and holds tables, which are append-only with a sequence. No outbox table |
| Daily accrual records | Number of accounts, in a burst after day close | Straight from Core's accrual table, onto its own topic. No outbox table |
| Core state changes: accounts, configuration, seizures, limits | Low | A real outbox table |

- The one real outbox is partitioned by time and kept for days. Old partitions are dropped whole; rows are never deleted one by one, which is what causes table bloat.
- Tailing the log avoids the classic polling defect, where a row with a lower id commits after a higher one and is skipped.
- `balance.changed` is not stored. The relay derives it from `transaction.posted`, which already carries the resulting balances.
- Relay lag is an alert signal with a threshold, since every consumer's freshness depends on it.

## Audit and compliance

The core's job is to make every balance provable and every action attributable. Compliance decisions are made by plugins; the evidence for them is stored in the core.

**Audit guarantees built into the core.**

1. **Append-only money records.** Postings, holds and transactions are never updated or deleted. The database role the service runs as has no update or delete rights on those tables.
2. **Tamper evidence.** Postings are hash-chained per account, over a hash of each posting's metadata so that a personal field stays redactable. A periodic root hash is signed and written to write-once storage outside the core's control.
3. **Command log.** Every command is recorded with actor, authentication context, on-behalf-of, time, payload hash, outcome and correlation id. Rejected commands are recorded too.
4. **Configuration history.** Every version of every product, rule and reference item is kept with proposer, approver and effective dates.
5. **Reproducibility.** A system-generated posting (interest, fee, tax) stores the product version and inputs used. An auditor can recompute it and get the same amount.
6. **Bitemporal queries.** Booking time and value date together answer "what was the balance on date X, as we knew it on date Y".
7. **Segregation of duties.** Maker-checker on manual postings, configuration, limit overrides and block removal. Role and attribute based authorisation on every command. Break-glass access is time-limited and logged.
8. **Read audit.** Staff access to account data is logged, not only writes.

Together these answer the standard audit question for any posting: who or what caused it, under which rule version, approved by whom, and has it been altered since.

**Compliance: what the core provides and what plugins do.**

| Requirement | Core provides | Plugin does |
| --- | --- | --- |
| Sanctions and fraud screening | Pre-commit hook; decision stored on the transaction | Screens, manages cases |
| Transaction monitoring (AML) | Complete event stream | Detects patterns, files reports |
| Freezes and legal orders | Block types on accounts: debit block, credit block, full freeze, earmarked amount with reason and authority reference | Receives and tracks the orders |
| KYC gating | Account cannot activate until an external party-status flag is set | Verifies identity, sets the flag |
| Data protection | No customer-master data; payment data typed, classified and field-encrypted; region pinning per tenant | Customer master handles access and erasure requests |
| Record retention | Retention class per record type; legal hold flag that suspends deletion | Archive storage |
| Client money safeguarding | Account flags and daily reconciliation against safeguarding accounts | Reports to the regulator |
| Crypto travel rule | Stores the reference to originator and beneficiary data on the transaction | Custody or rail adapter exchanges the data |
| Loan loss accounting | Arrears days, schedule and cash-flow events | Staging and expected-loss calculation |
| Tax reporting | Withholding calculation and postings | Builds and files the reports |

**Retention versus erasure.** Financial records must be kept for years by law, and personal data must be erasable. Keeping customer-master data out of the core resolves most of that conflict: the ledger keeps a party id forever, and the customer master deletes what that id points to.

**Payment data stays in the ledger.** Counterparty name, account identifier and reference text are part of the payment and are kept as long as the posting. They are financial record data, so retention rules govern them. A separate store would need the same retention, access control and audit trail, plus a join on every transaction list.

Controls that follow from holding it:

1. Metadata fields are typed and classified. The system knows which fields are personal data; there is no free-form blob.
2. Personal fields are encrypted at field level and masked in logs and in staff views without a need-to-know role.
3. The hash chain covers a hash of each posting's metadata, not the metadata itself. A field can then be redacted under legal order without breaking the chain.
4. Events carry these fields only on topics with restricted consumers. The warehouse receives them under its own access controls.

Open point: an erasure request from a counterparty who is not a customer. Retention law most likely overrides it for the retention period, which needs a data protection opinion per jurisdiction.

**Resilience targets belong here too.** Ledger: no acknowledged posting is ever lost, which means synchronous replication. Core and gateway can tolerate short recovery windows because their commands are idempotent and replayable.

The exact list depends on jurisdiction and licence type, which is open decision D4 below.

## Reporting and data warehouse

The core serves no reports. Data leaves through the public event stream into a warehouse, and the warehouse proves daily that it matches the ledger.

**Three kinds of read, three places.**

| Need | Example | Served from | Freshness |
| --- | --- | --- | --- |
| Operational read | Balance, last 50 transactions, account state | Ledger and Core APIs, backed by read replicas or a read model | Real time |
| Operational control | Today's postings by type, open reconciliation breaks, day-close totals | Read model fed by events | Minutes |
| Analytical and regulatory | Balances by product, liquidity, arrears ageing, tax and regulator filings | Warehouse | Hours to daily |

**How data reaches the warehouse.**

1. **Events are the primary feed.** The warehouse is a consumer of the same public contract plugins use. Raw events land in an immutable, append-only layer and are modelled from there.
2. **Daily control snapshot.** At business-day close the ledger exports every account's balance per asset, with a signed total. The warehouse recomputes balances from events and compares. A mismatch is a reconciliation break, not a rounding note.
3. **Reference data as events plus snapshots.** Product versions, the asset registry, GL mappings and calendars are published as events, with periodic full snapshots for slowly changing dimensions.
4. **Replay for backfill.** A new report or a rebuilt model replays from the retained event archive.

Change-data-capture on the core's tables is the common shortcut and the wrong primary path. It couples every report to internal schemas, so every refactor in the core breaks reporting.

**Warehouse model.**

- **Facts:** posting line, hold, daily accrual, account-day balance snapshot.
- **Dimensions:** account, product version (history kept), asset, GL code, calendar, tenant, party.
- **Party data is joined in the warehouse** from the customer master, under the warehouse's access controls. It never passes through the core.
- **Both times are kept.** Booking time and value date on every fact allow a regulator filing to be reproduced exactly as submitted, even after back-valued corrections.
- **Amounts stay in native asset units.** Valuation into a reporting currency happens in the warehouse using end-of-day rate sets from the rate provider. Each valued figure records which rate set it used.
- **Lineage.** Every reported number traces back to event ids, and from there to transactions in the ledger.

**What is built on top.**

- **Finance:** the GL feed (postings aggregated per GL code, asset and day), trial balance, subledger-to-GL reconciliation.
- **Regulatory:** liquidity, large exposures, deposit guarantee single-customer view, statistical returns, tax reporting. Which ones depends on jurisdiction.
- **Management:** balances and margin by product, arrears, cohort behaviour.

**Customer statements are not a warehouse job.** They must be exact and timely, so a statement service builds them from the ledger, as the next section describes.

**Rules.**

1. The ledger is the truth. The warehouse reconciles to it every day and never the other way round.
2. No report queries a core database.
3. Nothing in the warehouse writes back to the core except through the command API, like any plugin.

## Statements and transaction access

Both read the ledger's own data through its query API, addressed by per-account sequence number. Neither needs a second copy of the transactions to start with.

**Transaction list for an app.**

- The app talks to its backend, the backend calls Core's query API, Core reads from Ledger replicas. The core is never exposed to the internet directly.
- `GET /accounts/{id}/transactions?before={sequence}&limit=50` pages by sequence number. Paging is stable while new postings arrive, and there is no offset scan.
- `GET /accounts/{id}/balances` returns booked, pending, reserved and available in one consistent read.
- `GET /accounts/{id}/holds` returns pending items. When a hold is captured, the booked transaction references the hold id, so the app replaces the pending line with the booked one.
- Display data (counterparty name, reference text, merchant, network and chain transaction id) is written into the transaction's metadata by the rail adapter at posting time. The list needs no join. Fields holding personal data are typed, classified and encrypted at field level.
- Read-your-writes: every command response includes the new balances and the sequence number. A query may pass that sequence as a minimum, and the API serves it from the primary if the replica is behind.
- No polling. The app backend consumes `transaction.posted` and hold events and pushes to the device.
- Authorisation is by party role on the account, checked in the backend and again in Core.
- Open-banking account access is another client of the same API through the gateway.

A dedicated read model fed by events becomes worthwhile when the app needs full-text search, categorisation or cross-account views. It is then an addition; the API contract above does not change.

**Periodic statements.**

1. The product's statement-cycle block decides when a period ends, for example monthly or quarterly.
2. Core asks the ledger to cut the period. The cut is a sequence range per account, from N to M, with the opening balance before N and the closing balance at M. Core emits `statement.period_closed` with those four values.
3. A statement service fetches postings N to M from the query API and renders the document: PDF for people, a structured bank-statement format for companies.
4. It verifies that opening balance plus the postings equals closing balance, stores the document with its hash in the document store, and emits `statement.issued`.

Rules:

- A statement is never reissued or changed. A back-valued correction appears in the next statement with its own value date.
- One statement per ledger account, so one per asset. A combined document for a multi-currency container has one part per asset and no cross-asset total, unless a stated rate and date are printed with it.
- Accrued interest, reserved amounts and seizure payouts appear because they are postings or holds like any other.

**Balance confirmations.** A year-end balance certificate or an auditor's confirmation is a ledger query for the closing snapshot of a given business date, signed and stored the same way. Tax certificates are built by the tax plugin from `interest.capitalised` and `tax.withheld` events.

## Cross-cutting decisions

- **Idempotency everywhere.** Every command takes a caller-supplied key. The result is stored with the key and returned on replay. This is what makes retries, recovery and at-least-once delivery safe.
- **No distributed transactions.** Core records an intent, calls Ledger with an idempotency key, then records the outcome. A recovery job retries intents with no outcome. The ledger decides; Core converges.
- **Injectable clock.** Time comes from a per-tenant clock service, never from the system call. Tests and product simulations move time forward; production does not.
- **No batch window.** There is no end-of-day stop. Accrual and schedules run as per-account jobs around the clock. "Business day close" is a marker per calendar, not a system state.
- **Tenancy.** Tenant id on every row and every event from day one. Isolation level (shared tables with row-level security, schema per tenant, database per tenant) is open decision D2.
- **Hot accounts.** Internal accounts such as fee income receive a posting from almost every transaction and become a lock bottleneck. They are flagged as unchecked: no balance constraint, and their balance and sequence numbers are assigned by an asynchronous aggregator. This is the one stated exception to balances updated atomically with postings; the postings themselves stay atomic.
- **Reconciliation is a feature.** Ledger against custody and nostro, ledger against GL, ledger against warehouse. Each runs daily and produces break events with an owner.
- **API style.** Commands and queries are separate. Commands are synchronous and return a final accepted or rejected result; nothing about money is "eventually accepted".

## Security and trust boundaries

Every caller is one of four kinds of principal, and each kind gets its own credential type, scope and network path. The ledger trusts only Core; nothing else can reach it.

**Principals.**

| Principal | Authenticates with | Authorised by | Reaches |
| --- | --- | --- | --- |
| Service (Ledger, Core, Gateway) | Mutual TLS with short-lived workload certificates | Fixed allow-list of caller and operation | Core to Ledger; Gateway to Core. Nothing else |
| Channel or bank system | OAuth client credentials or mutual TLS, per tenant | Scopes per command and query, plus party role on the account | Command and query API at the gateway edge |
| Staff | The institution's identity provider, with multi-factor sign-in | Roles and attributes, maker-checker on sensitive commands | Back-office console only; no direct API or database |
| Plugin | One credential per plugin, per tenant, per environment | The contracts it is registered for, and nothing wider | Its contract endpoints through the gateway |

**Rules.**

- The end customer never authenticates to the core. The channel does that and passes the party id as on-behalf-of. Core checks the party's role on the account and logs both identities.
- A plugin credential is scoped to contract, tenant and transaction types. A statement plugin cannot post. A rail adapter can post only its own transaction type codes and only to its own settlement accounts.
- Hook and port calls from Core to a plugin are signed and carry a tenant. Plugin responses are validated against the contract schema; a malformed veto counts as a timeout and follows the fail policy.
- Plugins run outside the core's network zone. Third-party plugins get no route to Ledger, Core's database or the broker's internal topics.
- No human has standing write access to a production database. Break-glass is a time-limited role with a ticket reference, a second approver and a session recording, and emits `access.break_glass_used`.
- Secrets live in a secrets manager and are injected at start. None are in configuration, product definitions or events.

**Keys and encryption.**

- Encryption in transit everywhere, including inside the cluster. Encryption at rest for databases, backups, the broker and the event archive, with keys per tenant where the isolation model allows it.
- Keys are held in a key management service backed by a hardware security module. The core never sees raw key material.
- Three signing uses need the HSM: the periodic root hash of the posting chain, the daily control snapshot, and webhook signatures.
- Crypto asset keys are not the core's problem by design. They stay with the custody provider. The core holds only the credential to instruct the custodian, and withdrawal instructions above a threshold need a second approval at the custodian as well.
- Key rotation is routine and tested. Signed artefacts carry a key id so old signatures stay verifiable.

**Threats the design must answer.**

| Threat | Control |
| --- | --- |
| Insider posts money to their own account | Maker-checker on manual postings, staff cannot act on accounts where they hold a party role, daily review of adjustment postings |
| Compromised plugin credential | Narrow scope, per-tenant credential, rate limit, anomaly alert on posting volume per credential, one-step revocation |
| Compromised Core issues bad postings | Ledger invariants still hold; internal accounts carry posting-type allow-lists; reconciliation against nostro and custody detects the outflow |
| Database administrator alters history | Append-only grants, hash chain, signed roots stored outside the core's control |
| Replay or duplicate submission | Idempotency keys, signed requests with expiry |
| Cross-tenant read or write | Tenant taken from the credential, never from the payload; enforced again at the data layer (D2) |
| Malicious product configuration | Schema validation, bounds, maker-checker, simulation before activation |

A formal threat model and an external penetration test are go-live gates, not later work. Card data is out of scope: card numbers stay with the card processor and never enter the core.

## Availability, recovery and capacity

The ledger is the only component whose loss is unrecoverable, so it gets synchronous replication across zones and a tested restore. Everything else is rebuilt from the ledger, the outbox and idempotent retries.

**Topology.** One primary region with three availability zones, and one recovery region. Ledger and Core databases run a primary with a synchronous standby in a second zone and automatic failover. The recovery region receives asynchronous replication plus continuous log archiving. Active-active across regions is rejected for the ledger: balance checks need one writer per account.

**Proposed targets, to be confirmed** with the first tenant and its regulator. None of these are measured.

| Component | Zone failure | Region failure | Reason |
| --- | --- | --- | --- |
| Ledger | RPO 0, RTO under 1 minute | RPO under 1 minute, RTO under 2 hours | Acknowledged postings must survive; a region failover is a human decision |
| Core | RPO 0, RTO under 5 minutes | RPO under 1 minute, RTO under 2 hours | Intents without outcome are retried against the ledger after recovery |
| Gateway and broker | RPO 0 for the outbox, RTO under 15 minutes | RTO under 4 hours | Events are republished from the outbox; consumers deduplicate |
| Warehouse | RTO 1 business day | RTO 1 business day | Rebuilt by replay; no customer impact |

A region failover with asynchronous replication can lose the last seconds of acknowledged postings. The procedure therefore ends with reconciliation against rail, nostro and custody records for the gap window before the ledger reopens for debits. Whether that residual loss is acceptable, or the ledger needs a synchronous copy in a second region at a latency cost, is open decision D8.

**Degraded modes.** Each failure has a defined behaviour, not an improvised one.

| Failure | What still works | What stops |
| --- | --- | --- |
| Core down | Nothing new posts; balances are intact | All commands. Rail adapters queue inbound payments and retry |
| Gateway or broker down | Posting through internal channels; outbox grows | Events, webhooks, rails. Alert on outbox age |
| Screening hook down | Transaction types set to fail-open | Types set to fail-closed queue or reject |
| Rate or custody provider down | All other assets and rails | Conversions or that network's withdrawals; customer holds stay |
| Ledger read replica behind | Reads served from the primary for callers that pass a minimum sequence | Nothing; load on the primary rises |
| Scheduler behind | Customer postings | Accrual and fees run late and catch up in order by business date |

Stand-in processing, where a rail adapter approves card payments against a cached balance while the ledger is unreachable, is a business risk decision. It is off by default and listed as open decision D9.

**Backup and restore.**

- Continuous log archiving with point-in-time recovery for every database, plus daily full backups, stored encrypted in a second account and region with immutability.
- A restore is not proven until it is verified. Every restore drill recomputes balances from postings, checks the hash chain against the signed roots and compares totals to the last control snapshot.
- Restore drill quarterly, region failover drill twice a year, both in production-sized environments. These frequencies are proposals.
- Point-in-time recovery is never used to undo a business error. Bad postings are reversed by new postings. A restore to an earlier point would desynchronise the ledger from every rail and consumer.

**Capacity.** D1 needs numbers before it can be settled. Proposed design targets, to be replaced by the first tenant's real profile:

| Measure | Proposed target |
| --- | --- |
| Sustained posting rate | 1,000 transactions per second per ledger primary, with a peak of 3 times that for 15 minutes |
| Posting latency at the ledger | 99th percentile under 50 ms |
| Command latency end to end, without hooks | 99th percentile under 200 ms |
| Balance and transaction read | 99th percentile under 100 ms |
| Event publication lag | 99th percentile under 5 seconds |
| Daily accrual for all accounts of a calendar | Complete within 2 hours of close |

- Load tests run against a data set sized for year three, not an empty database. Performance on a ledger degrades with table size and hot accounts, not with request rate alone.
- Admission control sits at the gateway edge and in Core: per-tenant and per-credential limits, bounded queues, and rejection with a retry hint before the ledger saturates. Background work (accrual, statement cuts, replays) yields to customer postings.
- Scale-out path, in order: read replicas, hot-account splitting, partitioning the ledger by tenant, then by account range. Partitioning by account range makes a cross-partition transfer a two-step movement through a transit account, which is why it comes last.

## Deployment, schema change and data lifecycle

There is no maintenance window, so every release and every schema change must run while postings continue. That rule shapes how the ledger schema may change and how old data leaves the hot tables.

**Releases.**

- Rolling deployment with two adjacent versions running side by side. Every release is compatible with the one before it in API, events and schema; skipping a version is not supported.
- New behaviour ships dark behind a flag per tenant and is switched on separately from the deploy. Rollback is redeploying the previous version, and it must work after the flag has been on.
- The three services release independently. Contract tests between Core and Ledger, and between Core and Gateway, gate each pipeline.
- Code changes that alter a calculation (a rounding fix in a feature block) are new block versions. Accounts keep the pinned version until migrated, so a deploy never changes the result of a past or in-flight period. This is what keeps the reproducibility guarantee true across releases.
- Production changes go through the same maker-checker principle as configuration: an author, a reviewer, an automated pipeline, and a record tying the deployed artefact to its commit.

**Schema change.** Expand, migrate, contract, in three separate releases.

1. Expand: add the new column or table. The old code ignores it.
2. Migrate: new code writes both forms; a throttled background job backfills.
3. Contract: remove the old form once no running version reads it.

Rules specific to the ledger:

- Postings, transactions and holds only ever gain nullable columns. Existing rows are never rewritten, because that would break the hash chain and the append-only grants.
- The hash covers a versioned canonical form of the posting. A new field enters the hash only from a stated sequence number on, and the verifier knows both forms.
- No change takes a lock that blocks posting. Index builds and constraint validation run online; a migration that cannot is redesigned.
- Every migration is rehearsed on a production-sized copy with timing recorded before it is approved.

**Configuration promotion.** Product definitions and reference data move from test to production as signed bundles through the admin API. The production approval is a separate maker-checker step by the tenant's own staff. Environments other than production never hold real customer data; test data is synthetic or masked.

**Data lifecycle.** The postings table grows without bound and nothing in it may be deleted early. Volume is controlled by partitioning and tiering, not by purging.

| Data | Hot store | Then | Deleted |
| --- | --- | --- | --- |
| Postings, transactions | Partitioned by booking month; recent partitions on the primary | Closed partitions become read-only, are exported to the archive with their hash roots, and may be detached after the online period | When the retention class expires and no legal hold applies |
| Holds | Open holds in a small table | Closed holds move with their month | As postings |
| Daily balance snapshots | Recent business dates | Month-end and year-end kept online; daily rows archived | As postings |
| Accrual records | Open period | Archived after capitalisation and the correction window | As postings |
| Command log, read audit | Recent months | Archive | Per retention class; often longer than postings |
| Outbox | Until published and past the replay window | Event archive in object storage | Per event type |
| Idempotency keys | A fixed window per key | Dropped | A late replay past the window is rejected, not re-executed |

- Per-account sequence numbers make archived history addressable. The query API serves old ranges from the archive, slower and with a stated limit, so a statement reprint or an audit request needs no restore.
- Balances never depend on archived rows. A balance is the snapshot plus later postings, and the snapshot carries the hash-chain position it was cut at.
- Retention is executed, not only declared. A scheduled job per retention class deletes or anonymises expired records, skips anything under legal hold, and writes a deletion certificate with counts and hash roots.
- Back-valued postings set a practical limit: a value date older than the online accrual history is rejected or routed to manual approval. The limit is a product parameter.

How long postings stay online and when a closed account's rows may be archived is open decision D10.

## Observability and operations tooling

A core is run by its exception queues, so each failure path ends in a named queue with an owner, an age limit and a repair action. Staff repair through commands in a back-office console, never through SQL.

**Signals.** Technical metrics are not enough; the alerts that matter are financial.

| Signal | Alert when | Why |
| --- | --- | --- |
| Ledger invariant monitor: debits equal credits per asset, stored balance equals recomputed balance on a rolling sample | Any deviation | Should be impossible; a hit is a top-severity incident and stops the affected account |
| Hash-chain verification | Any mismatch | Tamper or corruption |
| Intents without outcome | Older than a few minutes | Core and Ledger have not converged |
| Outbox age and consumer lag | Above the publication target | Downstream is blind; AML monitoring is a consumer |
| Reconciliation breaks by type | Open past its age limit, or value above a threshold | Money is unexplained |
| Suspense and settlement account balances | Non-zero past the expected clearing time | The classic place losses hide |
| Hook latency, timeouts and fail-open count | Above budget | Screening is being bypassed or payments are slowing |
| Scheduler backlog by business date | Accrual or statement cut not complete by its deadline | Interest and statements will be late |
| Rejection rate by reason and tenant | Sudden change | A broken channel release or a misconfigured limit |
| Holds past expiry, held withdrawals without rail confirmation | Any, by age | Customer money is locked |

Every command carries a correlation id from the channel through Core, Ledger, outbox and plugin, in logs, traces and events. Logs hold ids and never balances with names. Service-level objectives are set per tenant on command success and latency, and an error budget decides when releases pause.

**Repair queues.**

| Queue | Fills when | Repair |
| --- | --- | --- |
| Stuck intents | The recovery job gave up after its retries; emits `command.intent_stuck` | Query the ledger by idempotency key, then confirm or mark failed. Never re-submit with a new key |
| Dead-letter events | A consumer or webhook keeps failing on one event | Fix the consumer and replay from that event. Per-account order is kept by parking the whole account's stream, not one event |
| Suspense items | Funds arrived that cannot be applied: unknown account, closed account, unsupported network, unmatched return. Emits `suspense.item_opened` | Apply to the right account, or return to sender; both are postings out of suspense that reference the item and emit `suspense.item_cleared` |
| Reconciliation breaks | A daily comparison differs | Assign, explain, correct by posting; the break closes only when the comparison passes |
| Failed schedule jobs | An accrual, fee or sweep failed for one account | Fix cause, rerun; jobs are idempotent per account and date and never skip a date |
| Rail exceptions | An adapter's state machine is stuck between hold and capture | Adapter-specific; the core side is always capture or release |

Suspense is one internal account per reason and asset, never a single catch-all. Each item is tracked individually with its age, so the account balance always equals the sum of open items.

**Manual adjustments.** Staff need to post, and that is the highest-risk function in the system.

- A manual posting is a normal transaction with a reserved type code, a reason code, a document reference, a maker and a checker. Amount thresholds raise the approval level.
- It can only hit accounts the type code allows. Posting directly to income, expense or position accounts needs a finance role.
- A correction is a reversal of the original plus a new posting. Reversal of a transaction that funded later spending may overdraw the account; the command states whether to force, hold or reject.
- Bulk corrections, for example after a mispriced fee run, are a file of adjustments approved as one batch with control totals, executed as individual idempotent transactions.

**Back-office console.** A first-party client of the command and query APIs, built with the core and shipped at step 2 of the build order, not after go-live. It covers account search by id, blocks and restrictions, holds, seizure orders, the queues above, manual adjustments, approvals, product and reference data, and day-close status. Customer names come from the customer master at display time. Every screen read is in the read audit.

**Runbooks.** Each alert above links to a runbook that states the customer impact, the first safe action and who may decide. The ones to write and rehearse before go-live: ledger failover, region failover, invariant breach, stuck day close for one calendar, duplicate or missing rail file, mass fee or interest error, key compromise, and tenant offboarding.

## Testing and assurance

Correctness is tested as invariants over generated histories, not as a list of example cases. The same checks that run in tests run continuously in production as monitors.

| Layer | What it proves | How |
| --- | --- | --- |
| Ledger invariants | The five invariants hold for any command sequence | Property-based tests with generated transactions, concurrent clients and replays; a model ledger in memory as the oracle |
| Deterministic simulation | Core and Ledger converge under crashes, timeouts, duplicate and reordered messages | Both services run in one process with the injectable clock, a simulated network and fault injection, replayable from a seed |
| Concurrency and isolation | No double spend, no lost update, limits hold under races | Targeted race tests on the real database at the production isolation level; history checking for anomalies |
| Product calculations | Interest, fees, tax and schedules match an independent calculation | Golden files reviewed by finance, plus a second implementation in a spreadsheet or script for each block; clock run across month ends, leap days, holidays and daylight-saving changes |
| Back-value and correction | Recalculation gives the same end state as if the posting had arrived on time | Metamorphic tests: apply postings in order and out of order, compare final balances and accruals |
| Contracts | Events and APIs stay compatible | Schema compatibility checks in CI, consumer-driven contract tests, the port conformance kits |
| Reconciliation in test | Every end-to-end test leaves the books provable | Each test run ends with the production reconciliations: recomputed balances, accrual control, warehouse control snapshot, zero suspense |
| Migration | Converted data is complete and correct | Covered in the migration section |
| Performance | The capacity targets hold at year-three volume | Load and soak tests on a seeded data set, with accrual and day close running during the load |
| Failure | The degraded modes behave as documented | Fault injection in a production-like environment: kill the primary, partition Core from Ledger, stall a hook, fill the outbox |
| Upgrade | Version N and N+1 run together | Every release is tested mixed with the previous one, with schema migration under load |
| Security | The controls in the security section work | Authorisation matrix tests for every command and role, dependency and image scanning, external penetration test |

Rules.

- A test that moves money asserts the full set of postings, not only the resulting balance. A balance can be right for the wrong reason.
- Every production incident and every reconciliation break becomes a regression test in the simulator before the fix ships.
- Rail and provider adapters are tested against a simulator of the counterparty that can misbehave: duplicate files, late returns, out-of-order callbacks, partial outages.
- Production-shaped data in test is synthetic. Masked copies of production are allowed only for migration rehearsal, under the same access controls as production.

**Evidence.** A regulated tenant has to show its auditors and supervisor that the system was tested, by whom, and against what requirement. Each release produces a retained evidence pack: requirement-to-test traceability for the regulated functions, test results, the reconciliation output of the release candidate, approvals, and the deployed artefact hash. User acceptance by the tenant's own finance and operations staff runs in a tenant-owned environment with the injectable clock, through at least one simulated month end and year end. Which functions count as regulated depends on D4.

## Account and product lifecycle edge cases

An account is closed only when its ledger account is at zero with no holds, no open accruals and no pending items. Every edge case below is a way of getting to that state, or a reason it cannot be reached yet.

**Closure is a process, not a command.**

1. Core accepts the closure request, emits `account.closure_started` and sets block credits, except for the rail returns still expected.
2. Open holds are captured or released. Standing sweeps and schedules are cancelled.
3. Interest is accrued to the closing date and capitalised early, with withholding. Fees due are charged pro rata as the product states.
4. The residual balance is paid out to a nominated account through a payment rail. A negative residual is collected, or moved to a receivable.
5. When the ledger account reads zero and the payout is confirmed, Core emits `account.closed`. The ledger account stays, read-only, for the retention period.

- Credits arriving after closure go to suspense and are returned to sender. A closed account never reopens; the customer gets a new one.
- An account under an active seizure order or a freeze cannot complete closure. The request stays pending.
- Amounts below the asset's minimum transferable unit, common with crypto, cannot be paid out. The product states whether they are waived to income or donated, and the customer agrees to that at opening.

**Other cases.**

| Case | Treatment in the core | Left to plugins or law |
| --- | --- | --- |
| Dormancy | The dormancy block counts days without customer-initiated activity. System postings such as interest do not reset it. On threshold it emits `account.dormant` and may restrict channels or stop fees | Thresholds, customer notices and reactivation checks |
| Unclaimed funds | After a further period, the balance moves to an internal unclaimed-funds account per asset or is paid to the authority, emitting `account.unclaimed_transferred`. The claim record stays so the owner can be repaid later | Whether, when and to whom is jurisdiction law and needs legal review |
| Deceased customer | Block debits on notification; accrual continues; existing seizure and collateral holds stay. Party roles change to the estate or heirs with documents, then normal closure | Evidence handling, joint-account survivorship rules, reporting to tax authorities where required |
| Insolvency of the customer | As above, with the administrator as the new party role | Order intake by the legal-orders plugin |
| Minor reaching majority, change of joint holders | Party role change with maker-checker; product migration if the product requires it | Identity checks |
| Negative interest | The same accrual with a negative rate. Capitalisation debits the customer; the product states a floor, an exempt amount, and whether the debit may overdraw | Customer consent and disclosure |
| Fee reversal and goodwill | A reversal transaction referencing the original fee, emitting `fee.reversed`. A goodwill credit is a separate type code hitting an expense account, not a negative fee | Complaint handling |
| Fee on insufficient funds | The fee block states: charge and overdraw, charge partially, defer to a receivable, or waive | Pricing rules |
| Loan charge-off | Stop or suspend interest recognition as the product states, move the exposure to a written-off account, keep the claim on the customer in memo form. Emits `loan.written_off`; later payments emit `loan.recovery_received` and post to recoveries | Provisioning, staging and the decision to write off |
| Overdrawn account never repaid | After the product's limit of days, the balance moves to a collections receivable and the account closes | Collections workflow |
| Product retirement | A retired version accepts no new accounts. Existing accounts stay pinned until a bulk migration, run as a scheduled, resumable job with a dry run and a per-account result | Customer notice periods |
| Asset delisting | Disable the asset for new credits, give a withdrawal window, then convert residuals at a stated rate or move them to unclaimed funds | Customer communication |

Bulk operations are the common thread. Rate changes, product migrations, fee runs and mass closures all touch every account of a product. Each runs as a resumable per-account job with a dry run, a control total, a rate limit and a stop switch. None is a single database statement.

## Payment mechanics the core must support

Rails stay outside, but every rail needs the same few things from the books: a settlement account to post against, a way to undo a payment that is not a reversal, and a business date. The core provides these as generic mechanisms and knows no scheme rules.

**Accounts behind a rail.** All are ordinary internal ledger accounts, opened per rail, asset and settlement cycle.

| Account | Represents | Reconciled against |
| --- | --- | --- |
| Nostro mirror | The bank's own money at a central bank, correspondent or scheme | The account statement from that institution, entry by entry |
| Vostro | Another institution's money held with this bank | Their mirror of it; it is a customer account with a bank as party |
| Settlement or clearing | Payments accepted for or from the rail but not yet settled | Scheme settlement reports; expected to return to zero each cycle |
| Transit | Money between two of the bank's own accounts or networks | Zero when both sides have booked |
| Suspense | Items that cannot be applied | Open item list |

An outgoing payment is: hold on the customer, capture to the settlement account when the rail accepts, settlement account to nostro when the scheme settles. An incoming payment runs the other way. The customer posting and the nostro posting are separate transactions linked by the rail reference, because they happen at different times.

**Undoing a payment.** A reversal means the original was wrong in the books. Everything else is a new transaction that references the original.

| Mechanism | Who starts it | Core treatment |
| --- | --- | --- |
| Reject before settlement | Rail or receiving bank | Release the hold, or reverse the capture if already captured |
| Return after settlement | Receiving bank | New credit to the sender's account with a return reason; to suspense if the account is closed. Emits `payment.returned` |
| Recall request | Sending bank or customer | No posting. The adapter emits `payment.recall_requested`; a case decides. If accepted, an optional earmark hold, then a new outgoing payment |
| Direct debit refund | Payer, within the scheme's refund period | Debit the creditor's account with back value where the scheme requires it. May overdraw the creditor; the product states the fallback |
| Card chargeback | Cardholder through the issuer | The card plugin emits `chargeback.received` and drives the stages; each stage is a posting between the customer or merchant and a dispute account. Provisional credits are postings, later confirmed or taken back |
| Internal error correction | Bank staff | Reversal with maker-checker |

Rules that follow:

- Every payment transaction carries the rail's end-to-end reference and the reference of the transaction it answers. The chain from original to return to re-credit is queryable in the ledger without the rail's database.
- Inbound postings are idempotent on the rail's own reference. A rail file delivered twice posts once.
- A debit that arrives for an account with insufficient funds is the rail adapter's decision to make before posting: reject, or post and overdraw. The ledger does not decide scheme liability.
- Returns can arrive long after the original and after the account has closed. The lifecycle section covers where the money goes.

**Cut-offs and dates.** A rail has its own calendar and cut-off, separate from the asset's calendar. The adapter sets the value date on each posting from the rail's rules; the ledger sets the booking date from its own calendar. Instant rails run every day, so a fiat asset with an instant rail still books on non-business days and value-dates per product rules. Core exposes the calendars through a query so adapters and channels quote the same dates.

**Liquidity.** Instant schemes and crypto networks need prefunded positions. The nostro mirror or custody-mirror balance is the limit, checked by the adapter, not by the customer's available balance. Treasury sees those balances through events and funds them with ordinary transactions. Intraday liquidity management itself is a treasury system and stays out.

**Bulk and files.** Salary runs and scheme files are many transactions with one control total. The adapter posts each payment as its own idempotent transaction and one summary entry to settlement. A file is never one giant ledger transaction.

## Accounting close and legal entities

The general ledger owns period close and the financial statements. The core's duty is narrower: deliver a feed that is complete for each business date, stop late entries into a closed period, and keep each legal entity's books balanced on their own.

**Division of work.**

| Topic | Core | General ledger, outside |
| --- | --- | --- |
| Daily feed | Movements per GL code, asset, entity and business date, with a control total. Complete once `business_day.closed` has fired for every calendar of that entity | Posts the feed, reconciles subledger control accounts |
| Period lock | A lock date per entity. Postings with a booking date in a locked period are impossible by construction; back-valued postings carry today's booking date and an old value date | Decides when a period closes and tells the core, which emits `accounting_period.closed` |
| Late adjustments | Post in the open period with a reference to the period they concern | Decides whether to reopen. A reopen emits `accounting_period.reopened` and needs finance approval |
| Accruals | Interest accruals are daily. Fees earned over time (annual fees, upfront loan fees) are accrued or deferred by the fee block on the same daily mechanism | Other accruals and provisions |
| Year end and P&L rollover | None. Income and expense accounts in the ledger are cumulative and never reset | Closes P&L to retained earnings in its own books |
| Revaluation | Provides position account balances per asset and entity. Posts the revaluation entry when a treasury or finance plugin commands it with a rate set; emits `revaluation.posted` | Owns the method, the rate source and the reporting currency |
| Trial balance | A subledger trial balance per entity and asset for any closed business date, from snapshots | The statutory trial balance |

Back-valued postings are the point where this meets the interest design. The booking-date view never changes after close, so the feed for a closed day is final. The value-date view changes, and affects only interest recalculation, which posts today.

**Legal entities and branches.**

- A tenant may run several legal entities. Every ledger account belongs to exactly one, and the entity is on every posting and event.
- A transaction that touches two entities must balance per entity and asset. Core adds the intercompany legs from the posting rules: each entity books a receivable or payable against the other. The ledger enforces the per-entity balance as a sixth invariant when more than one entity exists.
- Intercompany accounts are reconciled daily as mirror pairs. A difference is a break.
- A branch is a reporting dimension on the account, not a balancing unit, unless local law treats the branch as its own book. In that case it is modelled as an entity.
- Each entity has a functional currency for the GL feed. The ledger still stores native asset amounts only.

Adding the entity dimension after go-live means rewriting posting rules and touching the ledger's balancing check. It should be in the schema from step 1, even if the first tenant has one entity. That is open decision D11.

**Crypto in the books.** Customer crypto held in custody may sit on or off the institution's balance sheet depending on the accounting framework and the legal structure of custody. The ledger records the customer claim either way; whether those accounts map to GL codes or to memorandum accounts is GL mapping configuration, and needs an accounting opinion per tenant.

## Legacy migration and cutover

Migration loads accounts through the normal command API with opening-balance transactions, so migrated accounts obey every invariant from their first posting. Migrate by product cohort, not in one weekend, unless the legacy contract forces a single date.

**What is carried over.**

| Item | Approach |
| --- | --- |
| Accounts and terms | Opened through Core against a product version built to reproduce the legacy terms. Legacy account identifiers and customer-facing account numbers are kept as aliases |
| Balances | One opening transaction per account against a migration clearing account per asset and entity. That account must read zero when the cohort is done; the GL balances move in the same step |
| In-flight state | Open holds, pending payments, seizure orders, blocks, mandates and standing sweeps are recreated by command. Card authorisations in flight are the hard case and are cut over with the processor |
| Interest and fee state | Accrued-not-capitalised interest, period-to-date averages, fee counters, arrears days and loan schedules are loaded as opening state on the feature blocks, with the legacy figure stored for comparison |
| History | Not replayed as postings. Legacy transactions load into the archive tier as read-only history behind the same query API, flagged as migrated. Statements already issued are kept as documents |
| Dormancy and retention clocks | Original dates are carried; a migration must not reset them |

Each migrated account emits `account.migrated_in` with the legacy reference. Consumers treat it as an opening, not as customer activity.

**Proving it.**

- Reconciliation is automatic and total: account counts, balance per account and asset, control totals per product and GL code, open hold totals, accrued interest totals. Tolerance is zero for balances and a stated rounding bound for accruals.
- Parallel run before cutover: the legacy day's transactions are replayed into the new core, and end-of-day balances, interest and fees are compared per account. Every difference is explained as a legacy defect, a deliberate change, or a bug. At least one month end is covered.
- Legacy cores carry undocumented behaviour, especially rounding, day-count and fee edge cases. The decision per difference is: reproduce it in a block parameter, or accept it and tell the customer. It is never left unexplained.

**Cutover of one cohort.**

1. Rehearse the full sequence at least twice on production-sized data, timed.
2. Freeze product and reference data changes for the cohort.
3. Stop postings on the cohort in legacy at a rail cut-off. Rails queue or stand in.
4. Extract, load, reconcile. A failed reconciliation stops the cutover.
5. Switch routing: channels and rail adapters send the cohort's accounts to the new core. Routing is by account, held in the gateway.
6. Release queued payments. Legacy accounts are blocked and zeroed against the migration clearing account.
7. Run both day closes and compare. Hold the rollback option until the first day close reconciles.

**Rollback.** Before step 5 it is a restart of legacy. After customers have transacted on the new core, rollback means migrating back with the new postings, which is a second migration. That path is rehearsed for the first cohort and then retired; from there the plan is fix forward.

**Coexistence.** While both cores are live, transfers between a legacy account and a migrated account are external payments through a pair of intercore settlement accounts, reconciled daily. Reporting and the GL consume both feeds until the last cohort moves.

How much history is loaded and whether the first tenant migrates by cohort or on a single date is open decision D12.

## Tenancy operations and API lifecycle

A tenant is an operational unit with its own keys, quotas, calendars, configuration and release flags, not only an id on a row. The public API and the event contract follow one versioning rule: additive changes within a version, and a long, measured overlap between versions.

**Tenant lifecycle.**

1. Provision: tenant record, legal entities, encryption keys, region pin, database or schema per the isolation model (D2). Emits `tenant.onboarded`.
2. Bootstrap reference data from a template: assets, calendars, chart of internal accounts, transaction type codes, GL mapping. The template is a starting point the tenant then owns.
3. Register credentials, plugins, hook policies and webhook endpoints.
4. Load products through the promotion path and run the simulation suite.
5. Go live behind a per-tenant switch after the tenant's acceptance run.
6. Suspend (`tenant.suspended`): commands rejected, reads and exports still served.
7. Offboard (`tenant.offboarded`): full export of postings, snapshots, configuration history and audit logs in a documented format with hash roots, then deletion after the retention duty has passed to the tenant. This is the exit path the outsourcing section relies on.

**Isolation in operation.**

| Concern | Position |
| --- | --- |
| Noisy neighbour | Quotas per tenant on command rate, concurrent commands, query cost, scheduler slots and outbox throughput. Scheduled work is queued per tenant and served fairly, so one tenant's month-end accrual cannot delay another's postings |
| Large tenants | A tenant above a size threshold gets a dedicated ledger database, whatever D2 decides for the rest. The code path is the same |
| Releases | One code version for all tenants. Behaviour differs only by flags and configuration. Per-tenant code forks are refused |
| Release timing | Tenants on a later release ring get changes after the early ring has run through a day close. A regulated tenant can require notice before a change to a regulated function |
| Clocks and calendars | Per tenant. A business date for one tenant says nothing about another |
| Staff access | Platform staff have no access to tenant data by default. Support access is granted by the tenant, time-limited and visible in the tenant's read audit |
| Reporting and events | Topics and warehouse feeds are per tenant. No cross-tenant topic exists |
| Incidents | Status, impact and post-incident reports are per tenant |

**API lifecycle.**

- Versioning is by major version in the path for the command and query API, and by type version for events. Within a major version only additive changes are allowed: new optional fields, new event types, new enum values where the contract declared the enum open.
- Clients must ignore unknown fields and unknown event types. The conformance kits test that.
- A breaking change is a new major version run in parallel. The old one is supported for a stated period, proposed at 24 months for commands and events, to be confirmed with the first tenants. Banks change integrations slowly.
- Deprecation is measured, not announced and forgotten. Usage per version and per credential is tracked; removal happens when usage is zero or the period has ended, whichever is later for regulated tenants.
- Rate limits return a standard rejection with a retry hint. Rejected commands were not executed, and a retry with the same idempotency key is safe.
- Idempotency keys are remembered for a fixed, documented window. Error codes are a closed, versioned list; a channel can branch on them.
- Bulk endpoints and exports are asynchronous jobs with their own quotas, so they cannot starve interactive traffic.
- A sandbox environment per tenant, with the injectable clock and simulated rails, is part of the product. Integrators cannot test month end in real time.

## Operational resilience and outsourcing

For a regulated institution the core is a critical function, and if it is run by a vendor or on a public cloud it is a critical outsourcing. The platform must be able to hand each tenant the evidence its supervisor will ask for; the design work is making that evidence a by-product of normal operation.

Regimes such as the EU's DORA, the European outsourcing guidelines and the UK operational resilience rules set expectations of this kind. They are named here from memory. The applicable list and its exact requirements depend on D4 and D5 and need legal review before any commitment is made to a tenant.

| Expectation, in general terms | What the platform provides |
| --- | --- |
| Know your important services and how long each can be down | A map from business service (pay, receive, see balance, get paid interest) to components and plugins, with the recovery targets from the availability section. The tenant sets its own tolerance; the platform states what it can meet |
| Test severe but plausible scenarios | The failover and restore drills, with results shared per tenant. Tenants can take part in a drill |
| Detect, classify and report incidents on a deadline | Per-tenant incident records with start, detection, impact in accounts and value, cause and fix. Timestamps come from the monitoring signals, not from memory. Notification to the tenant within a contractually fixed time |
| Control third parties and their subcontractors | A register of every provider in the posting path: cloud, key management, broker, each plugin provider. For each: what fails if it fails, and the substitute |
| Audit and access rights | Tenant and supervisor can inspect controls, logs and evidence packs. Independent assurance reports are obtained on a regular cycle |
| Exit without disruption | The offboarding export, documented formats, and an exit plan tested by restoring an export into an independent environment |
| Data location | Region pinning per tenant for databases, backups, archives, logs and support access |
| Change management | Release evidence packs, notice of changes to regulated functions, and release rings |
| Concentration risk | Stated dependency on one cloud provider and region pair. Portability is kept by using standard components (PostgreSQL, a standard broker, object storage) and no provider-specific ledger logic |
| Business continuity for staff and process | Runbooks, on-call cover and a tested way to operate the back office during an outage of the console or identity provider |

Positions.

- Plugins are part of the tenant's outsourcing chain. A screening or custody provider behind a port is the tenant's third party if the tenant chose it, and the platform's subcontractor if the platform bundles it. The contract model must say which, per plugin.
- Fail-open on a compliance hook is a regulatory decision by the tenant, recorded with an approver. The platform does not choose it.
- A multi-cloud ledger is not proposed. It costs more in correctness risk than it buys in resilience. The answer to cloud failure is the recovery region, the tested restore, and the exit export.
- If the system is sold as software the tenant runs itself, most of this section becomes the tenant's duty and the product's job shrinks to making it achievable: documented procedures, drill tooling, evidence output.

Whether the platform is operated as a service or shipped as software is open decision D13, and it changes who owns every row in this table.

## Production readiness gaps

The functional design was ahead of the operational one. The table ranks what was missing by how firmly it would block a go-live, with the most blocking first. Ranks 1 to 6 stop a go-live outright; 7 to 10 stop the first audit or the first month end; 11 to 14 hurt within the first year.

| Rank | Gap | Why it matters | Now covered in | Still undecided |
| --- | --- | --- | --- | --- |
| 1 | Recovery targets, failover and tested restore | A supervisor will not approve a core without stated recovery objectives and drill evidence | Availability, recovery and capacity | All targets are proposals. Cross-region durability of the ledger (D8). Stand-in processing (D9) |
| 2 | Security model for services, staff and plugins | Plugins can post money. Without scoped credentials one compromised adapter reaches every account | Security and trust boundaries | Tenant isolation at the data layer (D2). Threat model and penetration test not done |
| 3 | Legacy migration and cutover | No institution starts empty. Migration is the usual cause of delay and of customer-visible errors | Legacy migration and cutover | History depth and cohort or single-date cutover (D12) |
| 4 | Repair queues, suspense handling and a back-office console | On day one something will not apply. Without tooling, staff fix it in SQL, which breaks the audit guarantees | Observability and operations tooling | Console scope per release. Age limits and thresholds per queue |
| 5 | Payment undo mechanics and settlement accounts | Returns, recalls and chargebacks arrive in the first week of live payments | Payment mechanics the core must support | Scheme-specific rules per rail, owned by each adapter |
| 6 | Capacity targets and load evidence | D1 cannot be settled, and hot-account behaviour is unknown until tested at volume | Availability, recovery and capacity; Testing and assurance | Real volume profile of the first tenant. Hot-account design against the gapless-sequence invariant |
| 7 | Legal entity dimension and period lock | Adding entities later changes the ledger's balancing check. Finance cannot close a month if late entries can land in it | Accounting close and legal entities | Entity in the schema from step 1 (D11). Crypto on or off balance sheet per tenant |
| 8 | Zero-downtime schema change on an append-only, hash-chained ledger | The first ledger migration after go-live is otherwise an outage or a broken chain | Deployment, schema change and data lifecycle | Canonical hash form and its versioning need a detailed design |
| 9 | Test strategy beyond ledger property tests, and audit evidence | Auditors ask for traceable evidence; simulation is the only way to test month end and failure handling | Testing and assurance | Which functions count as regulated (D4). Depth of the deterministic simulator |
| 10 | Operational resilience and outsourcing evidence | A regulated tenant cannot sign without audit rights, an exit plan and a third-party register | Operational resilience and outsourcing | Operating model (D13). All regime references need legal review |
| 11 | Account closure, dormancy, death, charge-off and other lifecycle ends | Rare per account, daily at scale. Each one improvised becomes a manual adjustment | Account and product lifecycle edge cases | Unclaimed funds and survivorship rules per jurisdiction |
| 12 | Archival and partitioning of postings, executed retention | Performance decays with table size, and a retention class with no deletion job is a finding | Deployment, schema change and data lifecycle | Online history depth (D10) |
| 13 | Tenant operations and API deprecation | The second tenant exposes every assumption made for the first; the first breaking change exposes the lack of a version policy | Tenancy operations and API lifecycle | Support periods. Dedicated-database threshold |
| 14 | Personal data in transaction metadata | Counterparty names and reference text are personal data held in immutable ledger rows, where retention and erasure meet | Decided in D7; the erasure question for non-customer counterparties needs a legal opinion | Tokenise display data in a separate store, or accept it as financial record data under retention law |

Not covered by this document at all, by choice: staffing and on-call organisation, vendor selection for cloud, broker and key management, cost, and the detailed design of any single rail.

## Build order, open decisions, risks

**Build order.** Each step ends with something that runs end to end.

1. Ledger: assets, accounts, transactions, holds, idempotency, outbox, hash chain. Property-based tests on the five invariants.
2. Core: account lifecycle and one hand-written product, a current account with fees and a limit.
3. Public event contract, schema registry, gateway with one simulated rail adapter.
4. Warehouse feed and the daily control snapshot with reconciliation.
5. Second product, a savings account with interest. Injectable clock and product simulation.
6. Extract feature blocks and the product definition format from the two real products.
7. Second fiat asset and conversion through a rate provider port.
8. First crypto asset through a custody port on a test network, with custody reconciliation.
9. Lending.
10. Production readiness for the first tenant: load test on year-three data, restore and failover drills, threat model and penetration test, two migration rehearsals, runbooks exercised.

**Open decisions.**

- **D1 Ledger storage.** PostgreSQL or a purpose-built ledger database. Settled by a target for sustained postings per second.
- **D2 Tenant isolation.** Shared tables, schema per tenant or database per tenant. Settled by who the tenants are and what their regulators accept.
- **D3 Product extensibility.** Feature blocks only, or sandboxed scripting as well. Settled after step 6.
- **D4 Jurisdiction and licence.** Bank, e-money institution, crypto service provider, or a vendor selling to them. Sets the compliance and reporting list.
- **D5 Customer.** One institution's own core, or a product sold to many. Changes how much configurability is worth paying for.
- **D6 Token fungibility across chains.** Decided: one asset per issuer claim, network as a rail attribute, bridged and wrapped tokens as separate assets. See the multi-asset section.
- **D7 Personal data in transaction metadata.** Decided: payment data stays in transaction metadata as financial record data under retention rules, with typed fields, field-level encryption and a hash chain over metadata hashes. Erasure requests from non-customer counterparties still need a data protection opinion per jurisdiction.
- **D8 Cross-region durability of the ledger.** Asynchronous replication to the recovery region with reconciliation after failover, or a synchronous copy in a second region at a latency cost. Settled by the tenant's tolerance for losing seconds of acknowledged postings.
- **D9 Stand-in processing.** Whether rail adapters may approve against a cached balance while the ledger is unreachable, with which limits, and who carries the loss. Off by default.
- **D10 Online history depth.** How long postings and daily snapshots stay on the primary before they are served from the archive, and the oldest value date a back-valued posting may carry without manual approval.
- **D11 Legal entity dimension.** Entity on every ledger account and per-entity balancing from step 1, or added when a multi-entity tenant arrives. Recommended: from step 1.
- **D12 Migration approach.** By product cohort or on a single date, and how much legacy history is loaded. Settled per tenant by the legacy contract and by what customers must see in the app.
- **D13 Operating model.** Run as a service by the platform team, or shipped as software the institution operates. Sets who owns recovery, incident reporting and the third-party register.

**Risks.**

- **R1 Generic product engine built too early.** The most common way core banking projects stall. Mitigation: two concrete products first, extraction at step 6.
- **R2 Pre-commit hooks on the hot path.** A slow screening provider becomes a payments outage. Mitigation: strict timeouts, explicit fail policy, few hooks.
- **R3 Back-valued postings.** Recomputing interest, fees and tax after a back-dated correction is where most subtle defects live. Mitigation: design recomputation into the interest block from the start and test it with the simulator.
- **R4 Event contract drift.** Once ten consumers depend on an event, it is an API. Mitigation: schema registry with compatibility checks in CI.
- **R5 Regulation leaking into the core.** Each jurisdiction-specific rule coded into the core makes the next market harder. Mitigation: keep rules in feature blocks, configuration and plugins.
- **R6 Warehouse divergence.** Lost or duplicated events silently corrupt reports. Mitigation: the daily control snapshot.
- **R7 Migration finds undocumented legacy behaviour.** Rounding, day-count and fee quirks surface only when balances are compared. Mitigation: parallel run across a month end, and an explicit decision per difference.
- **R8 Manual adjustments as a fraud and error path.** Staff postings bypass every product rule. Mitigation: maker-checker with thresholds, type-code allow-lists, no adjustments on accounts where the staff member holds a role, daily review.
- **R9 Operations tooling built last.** Without queues and a console, the first production exceptions are fixed in SQL. Mitigation: the console ships with step 2 and grows with each step.
- **R10 Ledger performance decays with size.** Hot accounts, the gapless sequence and an unpartitioned postings table all bite late. Mitigation: load tests on year-three data, partitioning from the first schema.
- **R11 Region failover loses acknowledged postings.** The asynchronous gap can hold completed payments. Mitigation: gap reconciliation against rails before reopening debits, or the synchronous option in D8.
- **R12 Plugin as the weakest link.** A third-party adapter holds a credential that can post. Mitigation: scoped credentials, posting allow-lists per type code, volume anomaly alerts, conformance and security review before enabling.
- **R13 Personal data accumulates in the ledger.** Free-text references can carry personal data that nobody classified. Mitigation: typed and classified metadata fields, field-level encryption, and a chain over metadata hashes so a field can be redacted under legal order.
- **R14 Recovery never rehearsed at production size.** A restore or failover that has only run on small data fails on the day. Mitigation: scheduled drills with verification, with results kept as evidence.
