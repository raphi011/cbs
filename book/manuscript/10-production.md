# Running it in production {#ch-production}

## Cross-cutting decisions

- **Idempotency everywhere.** Every command takes a caller-supplied key. The result is stored with the key and returned on replay. Every command also carries the time it was issued. One issued longer ago than the idempotency window is rejected before anything else, and keys are kept a margin longer than the window, so a key that has been dropped can never be taken for a new one. This is what makes retries, recovery and at-least-once delivery safe.
- **No distributed transactions.** Core records an intent, calls Ledger with an idempotency key, then records the outcome. A recovery job retries intents with no outcome. The ledger decides; Core converges.
- **Injectable clock.** Time comes from a per-tenant clock service, never from the system call. Tests and product simulations move time forward; production does not.
- **No batch window.** There is no end-of-day stop. Accrual and schedules run as per-account jobs around the clock. "Business day close" is a marker per calendar, not a system state.
- **Tenancy.** Tenant id on every row and every event. Tenants share tables under forced row-level security, and a routing table maps each tenant to its database (D2).
- **Hot accounts.** Internal accounts such as fee income receive a posting from almost every transaction and become a lock bottleneck. Whether they become unchecked accounts with an asynchronous aggregator, or are split while every balance stays atomic with its postings, is open decision D16.
- **Reconciliation is a feature.** Ledger against custody and nostro, ledger against GL, ledger against warehouse. Each runs daily and produces break events with an owner.
- **API style.** Commands and queries are separate. Commands are synchronous and return a final accepted or rejected result; nothing about money is "eventually accepted".

## Availability, recovery and capacity

The ledger is the only component whose loss is unrecoverable, so it gets synchronous replication across zones and a tested restore. Everything else is rebuilt from the ledger, the outbox and idempotent retries.

**Topology.** One primary region with three availability zones, and one recovery region. Ledger and Core databases run a primary with a standby in each of the two other zones and automatic failover. A commit waits for one of the two, so a zone failure costs no acknowledged posting and the next commit still has a standby to wait for. The recovery region receives asynchronous replication plus continuous log archiving. Active-active across regions is rejected for the ledger: balance checks need one writer per account.

**Proposed targets, to be confirmed** with the first tenant and its regulator. None of these are measured.

| Component | Zone failure | Region failure | Reason |
| --- | --- | --- | --- |
| Ledger | RPO 0, RTO under 1 minute | RPO under 1 minute, RTO under 2 hours | Acknowledged postings must survive; a region failover is a human decision |
| Core | RPO 0, RTO under 5 minutes | RPO under 1 minute, RTO under 2 hours | Intents without outcome are retried against the ledger after recovery |
| Gateway and broker | RPO 0 for the outbox, RTO under 15 minutes | RTO under 4 hours | The relay resumes from its last confirmed log position; consumers deduplicate |
| Warehouse | RTO 1 business day | RTO 1 business day | Rebuilt by replay; no customer impact |

: Proposed recovery targets {#tbl-recovery .stack}

A region failover with asynchronous replication can lose the last seconds of acknowledged postings. The procedure therefore ends with reconciliation against rail, nostro and custody records for the gap window before the ledger reopens for debits.

Three things inside the platform have diverged as well, and the procedure settles each before reopening:

- Core holds an outcome the Ledger lost. For every intent in the gap window Core asks the Ledger by idempotency key. A posting that is missing is driven again under the same key and transaction id; if it is now rejected, it becomes a reconciliation break, because the caller was told it had posted.
- The Ledger holds a transaction Core lost. Core lists the Ledger's transactions in the gap window and rebuilds the missing outcomes from them.
- Events were published for transactions that no longer exist. The relay's log position means nothing on the new primary, so it starts from the last per-account sequence the broker holds. A published event with no transaction behind it after the re-drive is a break, announced with `reconciliation.break_detected`, so consumers can correct what they derived.

Whether that residual loss is acceptable, or the ledger needs a synchronous copy in a second region at a latency cost, is open decision D8.

**Degraded modes.** Each failure has a defined behaviour, not an improvised one.

| Failure | What still works | What stops |
| --- | --- | --- |
| Core down | Nothing new posts; balances are intact | All commands. Rail adapters queue inbound payments and retry |
| Gateway or broker down | Posting through internal channels; outbox grows | Events, webhooks, rails. Alert on outbox age |
| Screening hook down | Transaction types set to fail-open | Types set to fail-closed are rejected. A rail adapter may keep the payment and retry the command; the core queues nothing |
| Rate or custody provider down | All other assets and rails | Conversions or that network's withdrawals; customer holds stay |
| Ledger read replica behind | Reads served from the primary for callers that pass a minimum sequence | Nothing; load on the primary rises |
| Scheduler behind | Customer postings | Accrual and fees run late and catch up in order by business date |

: Degraded modes {#tbl-degraded .stack}

Stand-in processing, where a rail adapter approves card payments against a cached balance while the ledger is unreachable, is a business risk decision. It is off by default and listed as open decision D9.

**Backup and restore.**

- Continuous log archiving with point-in-time recovery for every database, plus daily full backups, stored encrypted in a second account and region with immutability.
- A restore is not proven until it is verified. Every restore drill recomputes balances from postings, checks the hash chain against the signed roots and compares totals to the last control snapshot.
- Restore drill quarterly, region failover drill twice a year, both in production-sized environments. These frequencies are proposals.
- Point-in-time recovery is never used to undo a business error. Bad postings are reversed by new postings. A restore to an earlier point would desynchronise the ledger from every rail and consumer.

**Capacity.** PostgreSQL (D1) holds as long as these targets are met. Proposed design targets, to be replaced by the first tenant's real profile:

| Measure | Proposed target |
| --- | --- |
| Sustained posting rate | 1,000 transactions per second per ledger primary, with a peak of 3 times that for 15 minutes |
| Posting latency at the ledger | 99th percentile under 50 ms |
| Command latency end to end, without hooks | 99th percentile under 200 ms |
| Balance and transaction read | 99th percentile under 100 ms |
| Event publication lag | 99th percentile under 5 seconds |
| Daily accrual for all accounts of a calendar | Complete within 2 hours of close |

: Proposed capacity targets {#tbl-capacity}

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
| Holds | Hold events partitioned by month like postings; open holds in a small derived table | A month's hold events move with its postings | As postings |
| Daily balance snapshots | Recent business dates | Month-end and year-end kept online; daily rows archived | As postings |
| Accrual records | Open period | Archived after capitalisation and the correction window | As postings |
| Command log, read audit | Recent months | Archive | Per retention class; often longer than postings |
| Outbox | A few days after publication, as a safety margin; replay never reads it | Event archive in object storage | Per event type |
| Idempotency keys | In a table of their own, for the window plus a margin | Dropped | A late replay past the window is rejected on its issue time, not re-executed |

: Data lifecycle by record type {#tbl-lifecycle .stack}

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

: Financial alert signals {#tbl-signals .stack}

**Telemetry.** All three services are instrumented with OpenTelemetry and export to one collector per zone. Every command carries a correlation id from the channel through Core, Ledger, outbox and plugin, in logs, traces and events. Logs hold ids and never balances with names.

- **Traces across the outbox.** The event envelope carries the W3C trace context next to the correlation id. A consumer starts a new trace and links it to the publishing span. It does not continue the command's trace, because an event may be consumed hours later and that trace would never close.
- **Technical signals.** Posting latency at p50 and p99, row-lock wait per account, synchronous-standby lag, relay lag behind the write-ahead log, connection-pool saturation and the Core-to-Ledger error rate. They explain a financial alert; few of them page on their own.
- **Labels.** Metrics are labelled by tenant, service, command type, asset and rejection reason. Never by account or party: the values are unbounded and they are personal data. Account and party ids appear only in logs and trace attributes.
- **Never on the posting path.** Export is asynchronous and drops data under backpressure. Telemetry is sampled and may lose records. The command log and the audit trail are written in the transaction and lose nothing. Neither stands in for the other.
- **Where the monitors run.** The financial checks in [](#tbl-signals) are scheduled jobs that read a replica and publish their result as metrics. Alerting runs outside the primary region, so a region failure cannot silence its own alarm.
- **Synthetic tenant.** A test tenant posts between two of its own accounts every minute and waits for the event on a webhook. This catches the case where every signal is green and nothing posts.
- **Tenancy.** Traces and metrics are pinned to the tenant's region, like logs. Each tenant sees its own dashboards and nothing of another tenant's.
- **Plugins.** Each plugin contract names the metrics an adapter must emit: calls, latency, errors by class and queue depth. Hook latency is measured in Core, so a plugin cannot misreport it.

**Service-level objectives.** Objectives are set per tenant on command success and latency, and an error budget decides when releases pause. A command fails only when it times out or ends in a system error. A business rejection, such as insufficient funds or a blocked account, is a correct answer and counts as success. Otherwise one tenant's broken channel release would spend the budget and pause releases for everyone. The rejection rate has its own signal above.

**Repair queues.**

| Queue | Fills when | Repair |
| --- | --- | --- |
| Stuck intents | The recovery job gave up after its retries; emits `command.intent_stuck` | Query the ledger by idempotency key, then confirm or mark failed. Never re-submit with a new key |
| Dead-letter events | A consumer or webhook keeps failing on one event | Fix the consumer and replay from that event. Per-account order is kept by parking the whole account's stream, not one event |
| Suspense items | Funds arrived that cannot be applied: unknown account, closed account, unsupported network, unmatched return, screening veto on an inbound credit. Emits `suspense.item_opened` | Apply to the right account, or return to sender; both are postings out of suspense that reference the item and emit `suspense.item_cleared` |
| Reconciliation breaks | A daily comparison differs | Assign, explain, correct by posting; the break closes only when the comparison passes |
| Failed schedule jobs | An accrual, fee or sweep failed for one account | Fix cause, rerun; jobs are idempotent per account and date and never skip a date |
| Rail exceptions | An adapter's state machine is stuck between hold and capture | Adapter-specific; the core side is always capture or release |

: Repair queues {#tbl-queues .stack}

Suspense is one internal account per reason and asset, never a single catch-all. Each item is tracked individually with its age, so the account balance always equals the sum of open items.

**Manual adjustments.** Staff need to post, and that is the highest-risk function in the system.

- A manual posting is a normal transaction with a reserved type code, a reason code, a document reference, a maker and a checker. Amount thresholds raise the approval level.
- It can only hit accounts the type code allows. Posting directly to income, expense or position accounts needs a finance role.
- A correction is a reversal of the original plus a new posting. Reversal of a transaction that funded later spending may overdraw the account; the command states whether to force, hold or reject.
- Bulk corrections, for example after a mispriced fee run, are a file of adjustments approved as one batch with control totals, executed as individual idempotent transactions.

**Back-office console.** A first-party client of the command and query APIs, built with the core and shipped with the first product, not after go-live. It covers account search by id, blocks and restrictions, holds, seizure orders, the queues above, manual adjustments, approvals, product and reference data, and day-close status. Customer names come from the customer master at display time. Every screen read is in the read audit.

**Runbooks.** Each alert above links to a runbook that states the customer impact, the first safe action and who may decide. The ones to write and rehearse before go-live: ledger failover, region failover, invariant breach, stuck day close for one calendar, duplicate or missing rail file, mass fee or interest error, key compromise, and tenant offboarding.

## Testing and assurance

Correctness is tested as invariants over generated histories, not as a list of example cases. The same checks that run in tests run continuously in production as monitors.

| Layer | What it proves | How |
| --- | --- | --- |
| Ledger invariants | The ledger invariants hold for any command sequence | Property-based tests with generated transactions, concurrent clients and replays; a model ledger in memory as the oracle |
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

: Test layers {#tbl-tests .stack}

Rules.

- A test that moves money asserts the full set of postings, not only the resulting balance. A balance can be right for the wrong reason.
- Every production incident and every reconciliation break becomes a regression test in the simulator before the fix ships.
- Rail and provider adapters are tested against a simulator of the counterparty that can misbehave: duplicate files, late returns, out-of-order callbacks, partial outages.
- Production-shaped data in test is synthetic. Masked copies of production are allowed only for migration rehearsal, under the same access controls as production.

**Evidence.** A regulated tenant has to show its auditors and supervisor that the system was tested, by whom, and against what requirement. Each release produces a retained evidence pack: requirement-to-test traceability for the regulated functions, test results, the reconciliation output of the release candidate, approvals, and the deployed artefact hash. User acceptance by the tenant's own finance and operations staff runs in a tenant-owned environment with the injectable clock, through at least one simulated month end and year end. Which functions count as regulated depends on D4.

## Tenancy operations and API lifecycle

A tenant is an operational unit with its own keys, quotas, calendars, configuration and release flags, not only an id on a row. The public API and the event contract follow one versioning rule: additive changes within a version, and a long, measured overlap between versions.

**Tenant lifecycle.**

1. Provision: tenant record, legal entities, encryption keys, region pin, an entry in the routing table to a database (D2). Emits `tenant.onboarded`.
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
| Large tenants | A tenant above a size threshold gets a dedicated ledger database through the routing table (D2). The code path is the same |
| Releases | One code version for all tenants. Behaviour differs only by flags and configuration. Per-tenant code forks are refused |
| Release timing | Tenants on a later release ring get changes after the early ring has run through a day close. A regulated tenant can require notice before a change to a regulated function |
| Clocks and calendars | Per tenant. A business date for one tenant says nothing about another |
| Staff access | Platform staff have no access to tenant data by default. Support access is granted by the tenant, time-limited and visible in the tenant's read audit |
| Reporting and events | Topics and warehouse feeds are per tenant. No cross-tenant topic exists |
| Incidents | Status, impact and post-incident reports are per tenant |

: Tenant isolation in operation {#tbl-isolation .stack}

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

Regimes such as the EU's DORA, the European outsourcing guidelines and the UK operational resilience rules set expectations of this kind. They are named here from memory. The applicable list and its exact requirements depend on D4 and need legal review before any commitment is made to a tenant.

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

: Resilience expectations and platform evidence {#tbl-resilience .stack}

Positions.

- Plugins are part of the tenant's outsourcing chain. A screening or custody provider behind a port is the tenant's third party if the tenant chose it, and the platform's subcontractor if the platform bundles it. The contract model must say which, per plugin.
- Fail-open on a compliance hook is a regulatory decision by the tenant, recorded with an approver. The platform does not choose it.
- A multi-cloud ledger is not proposed. It costs more in correctness risk than it buys in resilience. The answer to cloud failure is the recovery region, the tested restore, and the exit export.
- The platform is operated as a service (D13), so it owns the evidence in this table. Shipped as software, most of it would become the tenant's duty.
