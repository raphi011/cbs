# Products and extension points {#ch-products}

## Configurability

"Everything configurable" is the wrong goal. The goal is five layers, each with a clear owner, and a hard line where configuration ends and code begins.

| Layer | What it holds | Changed by | Form |
| --- | --- | --- | --- |
| 1. Reference data | Assets, calendars, GL chart, transaction type codes, tenants | Operations | Tables behind an admin API |
| 2. Product definitions | Which feature blocks a product uses and their parameters | Product managers | Versioned, effective-dated documents with a schema |
| 3. Account overrides | Negotiated rate, custom limit, fee waiver, signing rule | Relationship staff | Values within bounds the product sets |
| 4. Rule expressions | Tiering, waiver conditions, eligibility | Product managers | A small non-Turing-complete expression language over a fixed context |
| 5. Feature blocks | New behaviour: a new interest method, a new repayment type | Engineers | Code implementing the block interface |

: The five configuration layers {#tbl-config .stack}

**Feature blocks.** A product is a composition of blocks: interest, fees, limits, overdraft, term and schedule, dormancy, statement cycle. Each block has a parameter schema and implements a fixed set of hooks: on open, before posting, after posting, on schedule, on close. A hook returns posting instructions and state changes; it never writes to the ledger directly.

**Posting rules are also data.** A transaction type code maps to which internal accounts and GL codes are hit. Charging a fee to a different income account is a configuration change.

**Properties every configuration item has:**

- Versioned and effective-dated. An account pins a product version; moving it to a new version is an explicit, audited operation.
- Schema-validated at write time.
- Maker-checker approval before activation.
- Simulatable. A product version can be run against a test ledger with an injected clock, for example 12 months of accrual in seconds, before it goes live.
- API-first, so configuration can live in git and be promoted between environments.

**Not configurable:** the ledger invariants, the event envelope, idempotency.

**Jurisdiction stays out of core code.** A rule that holds in one market (a protected allowance, an allocation order, a dormancy period) is a block parameter, configuration or a plugin. Each such rule coded into the core makes the next market harder.

**On scripting.** Some modern cores let banks write each product as code in a sandbox. It is the most flexible option and moves most of the complexity to the bank. Products are blocks and parameters; sandboxed scripting is added only if three or more real products cannot be expressed with them (D3). A generic product engine designed before real products exist is the most common way core banking projects stall.

## Pluggability

A plugin is an out-of-process component that talks to the core through one of four contracts. No plugin gets database access or runs inside the Ledger or Core process. First-party adapters run inside the Gateway; third-party plugins run outside it and connect over the network.

| Contract | Direction | Guarantee | Used for |
| --- | --- | --- | --- |
| Command API | Plugin to core | Synchronous, idempotent, versioned | Opening accounts, holds, postings; the same API channels use |
| Events | Core to plugin | Asynchronous, at-least-once, ordered per account | Notifications, statements, GL, reporting, AML monitoring |
| Pre-commit hooks | Core to plugin | Synchronous, bounded timeout, can veto | Sanctions screening, fraud scoring, external limit checks |
| Provider ports | Core to plugin | Synchronous or callback, per-port interface | Rate provider, custody provider, party lookup, document store |

: The four plugin contracts {#tbl-contracts .stack}

**Payment rails are plugins that combine these.** A SEPA or card adapter owns its message formats and its own state machine, and drives the core with hold, capture, release and post commands. The core has no knowledge of any rail.

**A plugin's own facts go out through the Gateway.** `payment.received`, `chargeback.received` and `statement.issued` are facts only a plugin knows. A first-party adapter writes them to the Gateway's outbox in the transaction that changes its state. A third-party plugin reports them with an idempotent command at the Gateway's edge, which writes the same outbox. No plugin writes to the broker.

**Pre-commit hooks are the dangerous contract.** Each one adds latency and an availability dependency to the posting path. Keep them few. Every hook declares a timeout, a fail-open or fail-closed policy and a veto action per transaction type, and every decision is stored with the command. The veto action is reject, or divert for inbound credits: the money is already at the bank, so it is booked to the screening suspense account and a case decides whether it is applied, returned or frozen.

**Each port ships with a conformance test kit.** A provider implementation passes the kit before it is enabled. That is what makes a second custody provider or rate source a replacement and not a project.

**First-party extension is different.** Product feature blocks run in-process inside Core and are written by the core team. They are extension points for behaviour, not for integration.
