# Events {#ch-events}

Events are business facts in the past tense, published as a stable public contract. They are not a dump of internal table changes.

**Catalogue.**

| Domain | Events | Emitted by |
| --- | --- | --- |
| Ledger | `transaction.posted`, `transaction.reversed`, `transaction.rejected`, `hold.created`, `hold.captured`, `hold.released`, `hold.expired`, `balance.changed`, `balance.value_dated_changed` | Ledger |
| Account | `account.opened`, `account.activated`, `account.blocked`, `account.unblocked`, `account.dormant`, `account.closed`, `account.terms_changed`, `account.product_migrated`, `account.party_role_changed`, `account.closure_started`, `account.unclaimed_transferred`, `account.migrated_in`, `account.identifier_assigned`, `account.identifier_retired` | Core |
| Interest and fees | `interest.accrued`, `interest.capitalised`, `fee.charged`, `fee.waived`, `tax.withheld`, `fee.reversed` | Core |
| Limits | `limit.changed`, `limit.breached`, `overdraft.entered`, `overdraft.exited` | Core |
| Lending | `loan.disbursed`, `instalment.due`, `instalment.paid`, `instalment.overdue`, `loan.rescheduled`, `loan.settled`, `loan.written_off`, `loan.recovery_received` | Core |
| Term deposits | `term_deposit.matured`, `term_deposit.renewed`, `term_deposit.broken_early` | Core |
| Conversion | `conversion.executed` with both legs, rate and rate source | Core |
| Configuration | `product.version_published`, `product.retired`, `asset.added`, `asset.status_changed`, `reference_rate.changed`, `config.change_approved` | Core |
| Operations | `business_day.closed`, `reconciliation.break_detected`, `reconciliation.break_resolved`, `command.intent_stuck`, `suspense.item_opened`, `suspense.item_cleared` | Core |
| Rails and custody | `deposit.detected`, `deposit.confirmed`, `withdrawal.broadcast`, `withdrawal.confirmed`, `withdrawal.failed`, `payment.received`, `payment.returned`, `payment.recall_requested`, `chargeback.received` | Gateway adapters |
| Compliance | `screening.decision_recorded`, `access.sensitive_read`, `access.break_glass_used` | Core, Gateway |
| Seizures | `seizure.registered`, `seizure.reserve_changed`, `seizure.paid_out`, `seizure.lifted` | Core |
| Statements | `statement.period_closed`, `statement.issued` | Core for the period cut; the statement service for the issue |
| Accounting | `accounting_period.closed`, `accounting_period.reopened`, `revaluation.posted` | Core |
| Tenancy | `tenant.onboarded`, `tenant.suspended`, `tenant.offboarded` | Core |

: Event catalogue {#tbl-events .stack}

**Design rules.**

- `transaction.posted` carries all its postings and the resulting balances. There is no per-posting event, so a consumer never sees half a transaction.
- `transaction.rejected` carries the reason: insufficient funds, blocked account, restriction. A hook veto is decided in Core before the ledger is called and is published as a screening decision.
- `interest.accrued` fires per account per day and dominates volume. It goes on its own topic so consumers opt in.
- Events carry enough state to be useful alone. A consumer should not need to call back for the balance.
- No customer-master data in payloads. Consumers that need a customer's name resolve the party id against the customer master. Payment data on a transaction, such as counterparty name and reference text, is classified as personal data and published only on topics with restricted consumers.

**Envelope.** Event id, type, schema version, tenant, aggregate id, per-aggregate sequence, occurred-at, booking time and value date where relevant, correlation id, causation id, trace context, actor. The CloudEvents format fits.

**Delivery.**

- Every event is committed in the same database transaction as the state change it describes. A relay tails the database's write-ahead log and publishes to the broker; it does not poll tables.
- Partitioned by account id, so order holds per account. There is no global order.
- At-least-once. Consumers deduplicate on event id.
- Schemas live in a registry. Only backward-compatible changes within a version; a breaking change is a new type version published in parallel.
- Replay comes from the broker's long-term storage or an event archive in object storage, never from the outbox. Any consumer can be replayed from a chosen point.
- External plugins that cannot consume the broker get signed webhooks with retries from the gateway.

[](#fig-events) shows the publication path. Three kinds of table feed the database's write-ahead log: the Ledger's append-only tables, Core's accrual table and Core's outbox. The relay tails the log and publishes to the broker. From there events go to consumers, to webhooks for external plugins, and into the archive that serves replay.

![How events leave the databases. Cylinders are stores.](figures/events.png){#fig-events width=84% alt="Flow diagram. Ledger tables, the accrual table and the Core outbox feed the write-ahead log. A relay reads the log and publishes to the broker. The broker feeds consumers, webhooks and an archive."}

**Keeping the outbox small.** Most events never touch an outbox table, because the data they describe is already an append-only log.

| Source | Volume driver | How it is published |
| --- | --- | --- |
| Ledger transactions and holds | Customer activity | Straight from the transactions and holds tables, which are append-only with a sequence. No outbox table |
| Daily accrual records | Number of accounts, in a burst after day close | Straight from Core's accrual table, onto its own topic. No outbox table |
| Core state changes: accounts, configuration, seizures, limits | Low | A real outbox table |

: Where events are published from {#tbl-outbox .stack}

- The one real outbox is partitioned by time and kept for days. Old partitions are dropped whole; rows are never deleted one by one, which is what causes table bloat.
- Tailing the log avoids the classic polling defect, where a row with a lower id commits after a higher one and is skipped.
- `balance.changed` is not stored. The relay derives it from `transaction.posted`, which already carries the resulting balances.
- Relay lag is an alert signal with a threshold, since every consumer's freshness depends on it.
