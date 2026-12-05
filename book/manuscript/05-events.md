# Events {#ch-events}

Events are business facts in the past tense, published as a stable public contract. They are not a dump of internal table changes.

**Catalogue.**

| Domain | Events | Emitted by |
| --- | --- | --- |
| Ledger | `transaction.posted`, `transaction.reversed`, `transaction.rejected`, `hold.created`, `hold.adjusted`, `hold.captured`, `hold.released`, `hold.expired`, `balance.changed`, `balance.value_dated_changed`, `transaction.metadata_redacted` | Ledger |
| Account | `account.opened`, `account.activated`, `account.blocked`, `account.unblocked`, `account.dormant`, `account.closed`, `account.terms_changed`, `account.product_migrated`, `account.party_role_changed`, `account.signing_rule_changed`, `account.closure_started`, `account.unclaimed_transferred`, `account.migrated_in`, `account.identifier_assigned`, `account.identifier_retired` | Core |
| Interest and fees | `interest.accrued`, `interest.capitalised`, `fee.charged`, `fee.waived`, `tax.withheld`, `fee.reversed` | Core |
| Limits | `limit.changed`, `limit.breached`, `overdraft.entered`, `overdraft.exited` | Core |
| Lending | `loan.disbursed`, `instalment.due`, `instalment.paid`, `instalment.overdue`, `loan.rescheduled`, `loan.settled`, `loan.written_off`, `loan.recovery_received` | Core |
| Term deposits | `term_deposit.matured`, `term_deposit.renewed`, `term_deposit.broken_early` | Core |
| Conversion | `conversion.executed` with both legs, rate and rate source | Core |
| Configuration | `product.version_published`, `product.retired`, `asset.added`, `asset.status_changed`, `reference_rate.changed`, `config.change_approved` | Core |
| Operations | `business_day.closed`, `reconciliation.break_detected`, `reconciliation.break_resolved`, `command.intent_stuck`, `suspense.item_opened`, `suspense.item_cleared` | Core |
| Rails and custody | `deposit.detected`, `deposit.confirmed`, `withdrawal.broadcast`, `withdrawal.confirmed`, `withdrawal.failed`, `payment.received`, `payment.returned`, `payment.recall_requested`, `card.authorised`, `chargeback.received` | Gateway adapters |
| Compliance | `screening.decision_recorded`, `access.sensitive_read`, `access.break_glass_used` | Core, Gateway |
| Seizures | `seizure.registered`, `seizure.reserve_changed`, `seizure.paid_out`, `seizure.lifted` | Core |
| Statements | `statement.period_closed`, `statement.issued` | Core for the period cut; the statement service for the issue |
| Accounting | `accounting_period.closed`, `revaluation.posted` | Core |
| Tenancy | `tenant.onboarded`, `tenant.suspended`, `tenant.offboarded` | Core |

: Event catalogue {#tbl-events .stack}

**Design rules.**

- `transaction.posted` carries all its postings and the resulting balances. There is no per-posting event, so a consumer never sees half a transaction. It touches several accounts, so it is published once per affected account, keyed by that account, with the account's posting sequence as the event's sequence. Every copy carries the whole transaction. A consumer that follows one account sees it in order; one that follows several deduplicates on the transaction id.
- `transaction.rejected` carries the reason: insufficient funds, blocked account, restriction. A hook veto is decided in Core before the ledger is called and is published as a screening decision.
- `interest.accrued` fires per account per day and dominates volume. It goes on its own topic so consumers opt in.
- Events carry enough state to be useful alone. A consumer should not need to call back for the balance.
- No customer-master data in payloads. Consumers that need a customer's name resolve the party id against the customer master. Payment data on a transaction, such as counterparty name and reference text, is classified as personal data. Each tenant has two topics: a public one, where events carry no personal fields, and a restricted one, where they carry them and only named consumers may read, such as the statement service, the transaction feed and AML monitoring. Access is a broker permission per consumer.

**Envelope.** Event id, type, schema version, tenant, legal entity (empty for an event of the whole tenant), aggregate id, per-aggregate sequence, occurred-at, booking time and value date where relevant, correlation id, causation id, trace context, actor. The CloudEvents format fits.

**Delivery.**

- Every event is committed in the same database transaction as the state change it describes. A relay tails the database's write-ahead log and publishes to the broker; it does not poll tables.
- Partitioned by account id, so order holds per account. There is no global order.
- The relay reads a publication: a named set of tables and columns that the owning service declares and versions. It is a contract between that service and the relay, covered by the contract tests, and a schema change behind it does not reach the relay. This is change-data-capture, but on a declared surface and not on internal tables.
- The relay is a process of its own in the Gateway deployable, with no route from the public edge. Its database credential can read the publications of the Ledger and of Core and nothing else, and it has no route to anything but the broker.
- At-least-once. Consumers deduplicate on event id.
- Schemas live in a registry. Only backward-compatible changes within a version; a breaking change is a new type version published in parallel.
- Replay comes from the broker's long-term storage or an event archive in object storage, never from the outbox. Any consumer can be replayed from a chosen point.
- External plugins that cannot consume the broker get signed webhooks with retries from the gateway.

[](#fig-events) shows the publication path. Three kinds of table feed the write-ahead log of their database: the Ledger's append-only tables, Core's accrual table and the outboxes of Core and the Gateway. The relay tails the log and publishes to the broker. From there events go to consumers, to webhooks for external plugins, and into the archive that serves replay.

![How events leave the databases. Cylinders are stores.](figures/events.png){#fig-events width=84% alt="Flow diagram. Ledger tables, the accrual table, the Core outbox and the Gateway outbox feed the write-ahead logs. A relay reads the log and publishes to the broker. The broker feeds consumers, webhooks and an archive."}

**Keeping the outbox small.** Most events never touch an outbox table, because the data they describe is already an append-only log.

| Source | Volume driver | How it is published |
| --- | --- | --- |
| Ledger transactions and holds | Customer activity | Straight from the transactions table and the hold event table, which are append-only with a sequence. A hold's life is a series of rows there: created, adjusted, captured, released, expired. No outbox table |
| Ledger rejections and value-date changes | Low | `transaction.rejected` from the Ledger's append-only command log, which records rejected commands with their reason. `balance.value_dated_changed` from the new versions of the value-date snapshot rows. No outbox table |
| Daily accrual records | Number of accounts, in a burst after day close | Straight from Core's accrual table, onto its own topic. No outbox table |
| Core state changes: accounts, configuration, seizures, limits | Low | A real outbox table |
| Rail, custody and plugin facts | Payment volume | The Gateway's own outbox table |

: Where events are published from {#tbl-outbox .stack}

- An outbox is partitioned by time and kept for days. Old partitions are dropped whole; rows are never deleted one by one, which is what causes table bloat.
- Tailing the log avoids the classic polling defect, where a row with a lower id commits after a higher one and is skipped.
- `balance.changed` is not stored. The relay derives one per account from `transaction.posted` and from the hold event rows, which already carry the resulting balances.
- Relay lag is an alert signal with a threshold, since every consumer's freshness depends on it.
