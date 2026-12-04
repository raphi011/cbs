# Reporting and customer data access {#ch-data}

## Reporting and data warehouse

The core serves no reports. It hands out two control exports per business date, the control snapshot and the GL feed, and everything else is built outside. Data leaves through the public event stream into a warehouse, and the warehouse proves daily that it matches the ledger.

**Three kinds of read, three places.**

| Need | Example | Served from | Freshness |
| --- | --- | --- | --- |
| Operational read | Balance, account state, an account's entries for staff, statements and open banking | Core's query API on Ledger replicas | Real time |
| Customer feed | The app's list of pending and booked lines with merchant and category | The transaction feed, a read model outside the core | Seconds |
| Operational control | Today's postings by type, open reconciliation breaks, day-close totals | Read model fed by events | Minutes |
| Analytical and regulatory | Balances by product, liquidity, arrears ageing, tax and regulator filings | Warehouse | Hours to daily |

: Three kinds of read {#tbl-reads .stack}

**How data reaches the warehouse.**

1. **Events are the primary feed.** The warehouse is a consumer of the same public contract plugins use. Raw events land in an immutable, append-only layer and are modelled from there.
2. **Daily control snapshot.** At business-day close the ledger exports every account's balance per asset, with a signed total. The warehouse recomputes balances from events and compares. A mismatch is a reconciliation break, not a rounding note.
3. **Reference data as events plus snapshots.** Product versions, the asset registry, GL mappings and calendars are published as events, with periodic full snapshots for slowly changing dimensions.
4. **Replay for backfill.** A new report or a rebuilt model replays from the retained event archive.

[](#fig-warehouse) shows both feeds. Events land in a raw, immutable layer and are modelled into facts and dimensions, where party data from the customer master is joined in. The daily control snapshot from the Ledger does not feed the model; it is compared with it. Reports are built only from the modelled layer.

![The warehouse feed and its daily control. The dashed line is the comparison, not a data feed.](figures/warehouse.png){#fig-warehouse width=95% alt="Flow diagram. The event stream fills a raw layer, which is modelled into facts and dimensions together with party data from the customer master. The Ledger's daily control snapshot is compared with the model. Finance, regulatory and management reports are built from the model."}

Change-data-capture on the core's tables is the common shortcut and the wrong primary path. It couples every report to internal schemas, so every refactor in the core breaks reporting.

**Warehouse model.**

- **Facts:** posting line, hold, daily accrual, account-day balance snapshot.
- **Dimensions:** account, product version (history kept), asset, GL code, calendar, tenant, party.
- **Party data is joined in the warehouse** from the customer master, under the warehouse's access controls. It never passes through the core.
- **Both times are kept.** Booking time and value date on every fact allow a regulator filing to be reproduced exactly as submitted, even after back-valued corrections.
- **Amounts stay in native asset units.** Valuation into a reporting currency happens in the warehouse using end-of-day rate sets from the rate provider. Each valued figure records which rate set it used.
- **Lineage.** Every reported number traces back to event ids, and from there to transactions in the ledger.

**What is built on top.**

- **Finance:** subledger-to-GL reconciliation, and the check of Core's GL feed (movements per GL code, asset, entity and day) against the same figures recomputed from events. The feed itself and the subledger trial balance come from Core, as the accounting section describes, because the general ledger needs them complete and with a control total.
- **Regulatory:** liquidity, large exposures, deposit guarantee single-customer view, statistical returns, tax reporting. Which ones depends on jurisdiction.
- **Management:** balances and margin by product, arrears, cohort behaviour.

**Customer statements are not a warehouse job.** They must be exact and timely, so a statement service builds them from the ledger, as the next section describes.

**Rules.**

1. The ledger is the truth. The warehouse reconciles to it every day and never the other way round.
2. No report queries a core database.
3. Nothing in the warehouse writes back to the core except through the command API, like any plugin.

## Statements and transaction access

Both read the ledger's own data through Core's query API, addressed by per-account sequence number.

**The query API.**

- `ListTransactions` pages an account's entries by sequence number: the page before a given sequence, newest first. Paging is stable while new postings arrive, and there is no offset scan. Each entry carries its type code, its metadata, the hold it captured and the transaction it reverses.
- `ListHolds` returns an account's open holds; `GetBalance` returns booked, pending, reserved and available in one consistent read.
- Display data (counterparty name and identifier, reference text, end-to-end reference, merchant at clearing, network and chain transaction id) is written into the transaction's metadata by the rail adapter at posting time. It is the bank's record of the payment and is served with the entry; personal fields are masked for staff without a need-to-know role.
- Read-your-writes: every command response includes the new balances and the sequence number. A query may pass that sequence as a minimum, and the API serves it from the primary if the replica is behind.
- Callers are the statement service, the transaction feed, the console and open-banking account access through the gateway. The end customer never calls it; a channel passes the party id as on-behalf-of and Core checks the party's role on the account.

The customer's transaction list in an app is not served from here. It needs the card processor's authorisation details and enrichment, which the core does not hold, so it is a read model of its own, described in the transaction feed chapter.

**Periodic statements.**

1. The product's statement-cycle block decides when a period ends, for example monthly or quarterly.
2. Core asks the ledger to cut the period. The cut is a sequence range per account, from N to M, with the opening balance before N and the closing balance at M. Core emits `statement.period_closed` with those four values.
3. A statement service fetches postings N to M from the query API and renders the document: PDF for people, a structured bank-statement format for companies.
4. It verifies that opening balance plus the postings equals closing balance, stores the document with its hash in the document store, and emits `statement.issued`.

Rules:

- A statement is never reissued or changed. A back-valued correction appears in the next statement with its own value date.
- One statement per ledger account, so one per asset. A combined document for a multi-currency container has one part per asset and no cross-asset total, unless a stated rate and date are printed with it.
- Capitalised interest, reserved amounts and seizure payouts appear because they are postings or holds like any other. Interest accrued but not yet capitalised is a Core record, not a posting; a statement shows it only if the statement service asks Core for the figure.

**Balance confirmations.** A year-end balance certificate or an auditor's confirmation is a ledger query for the closing snapshot of a given business date, signed and stored the same way. Tax certificates are built by the tax plugin from `interest.capitalised` and `tax.withheld` events.
