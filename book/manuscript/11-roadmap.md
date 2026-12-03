# Getting there {#ch-roadmap}

## Production readiness gaps

The functional design was ahead of the operational one. The table ranks what was missing by how firmly it would block a go-live, with the most blocking first. Ranks 1 to 6 stop a go-live outright; 7 to 10 stop the first audit or the first month end; 11 to 14 hurt within the first year. 15 and 16 were found in a later review and are not ranked: the first blocks the first inbound payment, the second blocks step 9 of the build order.

| Gap | Why it matters | Now covered in | Still undecided |
| --- | --- | --- | --- |
| 1. Recovery targets, failover and tested restore | A supervisor will not approve a core without stated recovery objectives and drill evidence | Availability, recovery and capacity | All targets are proposals. Cross-region durability of the ledger (D8). Stand-in processing (D9) |
| 2. Security model for services, staff and plugins | Plugins can post money. Without scoped credentials one compromised adapter reaches every account | Security and trust boundaries | Tenant isolation at the data layer (D2). Threat model and penetration test not done |
| 3. Legacy migration and cutover | No institution starts empty. Migration is the usual cause of delay and of customer-visible errors | Legacy migration and cutover | History depth and cohort or single-date cutover (D12) |
| 4. Repair queues, suspense handling and a back-office console | On day one something will not apply. Without tooling, staff fix it in SQL, which breaks the audit guarantees | Observability and operations tooling | Console scope per release. Age limits and thresholds per queue |
| 5. Payment undo mechanics and settlement accounts | Returns, recalls and chargebacks arrive in the first week of live payments | Payment mechanics the core must support | Scheme-specific rules per rail, owned by each adapter |
| 6. Capacity targets and load evidence | D1 cannot be settled, and hot-account behaviour is unknown until tested at volume | Availability, recovery and capacity; Testing and assurance | Real volume profile of the first tenant. Hot-account design against the gapless-sequence invariant |
| 7. Legal entity dimension and period lock | Adding entities later changes the ledger's balancing check. Finance cannot close a month if late entries can land in it | Accounting close and legal entities | Entity in the schema from step 1 (D11). Crypto on or off balance sheet per tenant |
| 8. Zero-downtime schema change on an append-only, hash-chained ledger | The first ledger migration after go-live is otherwise an outage or a broken chain | Deployment, schema change and data lifecycle | Canonical hash form and its versioning need a detailed design |
| 9. Test strategy beyond ledger property tests, and audit evidence | Auditors ask for traceable evidence; simulation is the only way to test month end and failure handling | Testing and assurance | Which functions count as regulated (D4). Depth of the deterministic simulator |
| 10. Operational resilience and outsourcing evidence | A regulated tenant cannot sign without audit rights, an exit plan and a third-party register | Operational resilience and outsourcing | Operating model (D13). All regime references need legal review |
| 11. Account closure, dormancy, death, charge-off and other lifecycle ends | Rare per account, daily at scale. Each one improvised becomes a manual adjustment | Account and product lifecycle edge cases | Unclaimed funds and survivorship rules per jurisdiction |
| 12. Archival and partitioning of postings, executed retention | Performance decays with table size, and a retention class with no deletion job is a finding | Deployment, schema change and data lifecycle | Online history depth (D10) |
| 13. Tenant operations and API deprecation | The second tenant exposes every assumption made for the first; the first breaking change exposes the lack of a version policy | Tenancy operations and API lifecycle | Support periods. Dedicated-database threshold |
| 14. Personal data in transaction metadata | Counterparty names and reference text are personal data held in immutable ledger rows, where retention and erasure meet | Decided in D7; the erasure question for non-customer counterparties needs a legal opinion | Erasure requests from counterparties who are not customers |
| 15. Account identifiers | Every inbound payment names an account by a number or address. Without a registry each adapter invents its own mapping, and closed or migrated accounts resolve differently per rail | Account identifiers | Own number range or partner-issued (D15). Rules for moving an identifier to a successor account |
| 16. Loan and term deposit mechanics | Loan servicing is in the core, but allocation order, early repayment, rescheduling, maturity and early withdrawal were not stated. They are the product rules that generate the most postings and the most corrections | Loans and term deposits | Component accounts in the ledger (D14). Allocation order and charge caps per jurisdiction |

: Production readiness gaps, most blocking first {#tbl-gaps .stack}

Not covered by this document at all, by choice: staffing and on-call organisation, vendor selection for cloud, broker and key management, cost, and the detailed design of any single rail.

## Build order, open decisions, risks

**Build order.** Each step ends with something that runs end to end.

1. Ledger: assets, accounts, transactions, holds, idempotency, outbox, hash chain. Property-based tests on the five invariants.
2. Core: account lifecycle and one hand-written product, a current account with fees and a limit.
3. Public event contract, schema registry, the account identifier registry, gateway with one simulated rail adapter.
4. Warehouse feed and the daily control snapshot with reconciliation.
5. Second product, a savings account with interest. Injectable clock and product simulation.
6. Extract feature blocks and the product definition format from the two real products.
7. Second fiat asset and conversion through a rate provider port.
8. First crypto asset through a custody port on a test network, with custody reconciliation.
9. Lending and term deposits: schedule, repayment allocation, early repayment, arrears, maturity and renewal.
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
- **D14 Loan components in the ledger.** One ledger account per component (principal, interest due, fees due, penalty interest), or one account with the split kept in Core. Recommended: per component, so allocation is postings and the invariants cover it. Settled by the capacity targets.
- **D15 Identifier issuance.** The tenant's own number range and bank code, or numbers issued by a partner institution through a provider port. Follows from D4.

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
