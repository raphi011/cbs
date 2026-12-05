# Design decisions {#ch-decisions}

The choices that shape the design, decided or open. The ids are fixed, because the code and its notes cite them as "book D2". A decided entry states the choice; the chapters carry the design that follows from it. An open entry says what settles it.

**Decided.**

- **D1 Ledger storage.** PostgreSQL: one database transaction inserts the postings and updates the balance rows. A purpose-built ledger database is considered only if the capacity targets cannot be met on one primary after the scale-out path in the availability section.
- **D2 Tenant isolation.** Shared tables with the tenant id first in every key and forced row-level security, plus a routing table from tenant to database. A tenant above a size threshold moves to a database of its own without a code change.
- **D5 Customer.** A product sold to many institutions, not one institution's own core. Configurability and tenant operations are worth their cost.
- **D6 Token fungibility across chains.** One asset per issuer claim, the network as a rail attribute, bridged and wrapped tokens as separate assets. See the multi-asset chapter.
- **D7 Personal data in transaction metadata.** Payment data stays in transaction metadata as financial record data under retention rules, with typed and classified fields and a hash chain over salted field hashes so a field stays redactable. No field-level encryption: every reader of the record needs the fields, so access control, masking and the read audit protect them. Whether retention overrides an erasure request needs a data protection opinion per jurisdiction.
- **D11 Legal entity dimension.** In the first schema: the entity is on every ledger account, posting and event, and every transaction balances per entity and asset, even in a tenant with one entity.
- **D13 Operating model.** Run as a service by the platform team. The platform owns recovery, incident reporting and the third-party register.
- **D14 Loan components in the ledger.** One ledger account per component: principal, principal due, interest due, fees due, penalty interest. Allocation is then postings and the invariants cover it. The same model serves multi-currency containers.
- **D17 Customer transaction feed.** A read model outside the core, fed by events and rebuilt from the query API. It merges booked entries and open holds with the card processor's authorisations and enrichment. The core serves the bank's record; it does not serve the app's list.
- **D18 Party kind.** Core holds whether a party is a natural or a legal person, fixed when the party becomes known. A product names the kinds that may own its accounts, and an account has a signing rule that only natural persons fulfil. Nothing else of the customer master is in the core.

**Open.**

- **D3 Product extensibility.** Feature blocks only, or sandboxed scripting as well. Scripting is added only if three or more real products cannot be expressed with blocks and parameters.
- **D4 Jurisdiction and licence.** Bank, e-money institution, crypto service provider, or a vendor selling to them. Sets the compliance and reporting list.
- **D8 Cross-region durability of the ledger.** Asynchronous replication to the recovery region with reconciliation after failover, or a synchronous copy in a second region at a latency cost. Settled by the tenant's tolerance for losing seconds of acknowledged postings.
- **D9 Stand-in processing.** Whether rail adapters may approve against a cached balance while the ledger is unreachable, with which limits, and who carries the loss. Off by default.
- **D10 Online history depth.** How long postings and daily snapshots stay on the primary before they are served from the archive, and the oldest value date a back-valued posting may carry without manual approval.
- **D12 Migration approach.** By product cohort or on a single date, and how much legacy history is loaded. Settled per tenant by the legacy contract and by what customers must see in the app.
- **D15 Identifier issuance.** The tenant's own number range and bank code, or numbers issued by a partner institution through a provider port. Follows from D4.
- **D16 Hot accounts.** Internal accounts that take a posting from almost every transaction, such as fee income, become a lock bottleneck. Either they are unchecked, with balance and sequence assigned by an asynchronous aggregator, which gives up invariant 5 for them; or invariant 5 holds for every account and a hot account is split into several. Settled by the load test on year-three data.
