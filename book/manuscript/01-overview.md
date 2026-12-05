# Overview {#ch-overview}

The core is a multi-asset double-entry ledger plus account and product lifecycle. Everything else plugs in through a small set of contracts.

- **Scope:** the core owns money movement on the books, account state, product terms, interest, fees and limits. Channels, KYC, payment rails, cards, custody, screening and reporting stay outside.
- **Services:** three deployables: Ledger, Core (accounts and products), Integration Gateway. Each is a modular monolith.
- **Assets:** every amount is an integer in the asset's smallest unit plus an asset id. EUR, JPY, BTC and USDC are rows in an asset registry, not code paths.
- **Configuration:** products are versioned, effective-dated data composed from feature blocks. New behaviour is a new block in code, not a scripting language.
- **Events:** each service writes facts to a transactional outbox. A stable, versioned public event contract is the main integration surface.

This is the design of the system as it is built, written from general knowledge of the domain. No vendor documentation or regulation was checked for it; every legal statement needs review before code depends on it. The choices that shape it, decided and open, are listed in the last chapter.

Not covered, by choice: staffing and on-call organisation, vendor selection for cloud, broker and key management, cost, and the detailed design of any single rail.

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
| Subledger to GL mapping | Yes | The mapping rules and the daily GL feed built from them; the GL itself is outside |
| Party reference (id, kind, role on account) | Reference only | Customer master lives elsewhere |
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
| Customer transaction feed, enrichment | No | A channel-side read model fed by events and the query API |

: What belongs in the core {#tbl-scope}

**Borderline calls, decided.** The rule used: a calculation is in the core only if its result must post in the same transaction as the event that triggers it.

| Capability | Decision | Why |
| --- | --- | --- |
| Loan servicing | In | Schedules, interest and arrears generate postings from terms, the same engine deposits use |
| Account identifiers | Registry in, proxy directories out | An inbound payment is posted or sent to suspense on the registry's answer, so it must agree with account state. Covers account numbers, virtual accounts and deposit addresses |
| Loan origination | Out | Workflow and decisioning; no balance exists until disbursement. It ends with two commands: open loan account, disburse |
| Tax withholding | Posting in, calculation behind a provider port | The customer must receive net interest atomically, but exemptions span a person's accounts and are jurisdiction law. Core ships a flat-rate default |
| Party roles on accounts | In | Owner, joint holder, signatory, beneficiary. Seizures, statements and authorisation all need them. Names and addresses stay out |
| Natural or legal person | Kind and signing rule in, the rest out | Which product a party may own and who may sign for an account are decided with the command. Legal form, beneficial owners and the checks on a company stay in the customer master |
| Velocity and spending limits | In | A limit that can be bypassed by a race is not a limit; it must veto in the posting path |
| Card and merchant-level limits | Out | Card processor knows merchant category and channel; it asks the core for a hold |
| Standing orders, scheduled payments | Out | They originate payments, so they belong to the payments plugin. Product-defined sweeps between a customer's own accounts are in |
| Statements | Period cut in, rendering out | Core fixes which postings belong to a statement; a plugin produces the document |
| Transaction feed for apps | Query API in, feed out | The core serves booked entries, open holds and balances. The feed merges them with the card processor's authorisations and enrichment, which the core never holds |
| Seizures and protected balances | Mechanism in, order intake out | Reserving money is core; receiving and tracking court orders is case management |

: Borderline capabilities, decided {#tbl-borderline .stack}

## Service cut: three deployables

Three services, split where the change rate, failure mode and trust level differ. Not by entity.

[](#fig-architecture) shows the three services and what surrounds them. Channels and back-office tools send commands to Core. Core sends posting and hold commands to the Ledger, which calls nobody. Both publish events through the Integration Gateway, which also carries Core's calls to screening hooks and provider ports. The warehouse and other event consumers only receive; rails and providers also send commands back.

![The three services and the four groups of plugins. Dashed lines are asynchronous events.](figures/architecture.png){#fig-architecture width=100% alt="Architecture diagram. Channels and back office call Core. Core calls the Ledger. Core and Ledger publish through the Integration Gateway, which connects the warehouse, event consumers, screening and rails and providers."}

Ledger is the only service that touches money and it calls nobody. Rail and custody adapters send commands back to Core through the same command API channels use.

| Service | Owns | Why it is separate |
| --- | --- | --- |
| Ledger | Assets, ledger accounts, transactions, postings, holds, balances | Strictest correctness, smallest API, changes rarely, write-heavy hot path, natural audit boundary |
| Core | Account lifecycle, product catalogue, contract engine, interest and fees, limits, scheduler, GL mapping | Changes weekly with product work; all business rules live here |
| Integration Gateway | Outbox relay to the broker, webhooks, adapter hosting (rails, custody, rates, screening), public API edge with the integrators' documentation | All third-party I/O; a slow provider must not stall posting; different security posture |

: The three services {#tbl-services .stack}

Rules that keep the cut honest:

- Each service has its own database. No cross-service table access.
- Core calls Ledger synchronously. Ledger calls nobody.
- Ledger knows nothing about products. Core sets constraints on the account (limit, restrictions) or passes them with a command, for example "reject if available balance drops below -500.00".
- Core never stores balances. It reads them from Ledger and may cache them.
- Inside Core, modules (accounts, products, interest, lending, scheduler) talk through in-process interfaces and own their tables. That makes a later split a deployment change, not a rewrite.

Candidates for a fourth service, only when load or team size forces it: lending and the scheduler.


**The path of one command.** [](#fig-command-path) follows a debit from the channel to the published event. Core records an intent before it calls anything. Pre-commit hooks may veto; a veto is recorded and nothing reaches the Ledger. Money that has already arrived cannot be refused, so a veto on an inbound credit diverts it to suspense instead. Otherwise the Ledger checks the balance constraints and posts in one database transaction, Core records the outcome, and the event follows asynchronously. If Core crashes between intent and outcome, a recovery job repeats the Ledger call with the same idempotency key.

![One command from channel to event. The dashed step happens after the response.](figures/command-path.png){#fig-command-path width=60% alt="Flow chart. The channel sends a command with an idempotency key. Core records an intent and asks the hooks. On a veto the command is rejected and the decision recorded. Otherwise the Ledger checks and posts, Core records the outcome, and events are published."}
