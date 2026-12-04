# Legacy migration and cutover {#ch-migration}

Migration loads accounts through the normal command API with opening-balance transactions, so migrated accounts obey every invariant from their first posting. Migrate by product cohort, not in one weekend, unless the legacy contract forces a single date.

**What is carried over.**

| Item | Approach |
| --- | --- |
| Accounts and terms | Opened through Core against a product version built to reproduce the legacy terms. Legacy account identifiers and customer-facing account numbers are kept as aliases |
| Balances | One opening transaction per account against a migration clearing account per asset and entity. That account must read zero when the cohort is done; the GL balances move in the same step |
| In-flight state | Open holds, pending payments, seizure orders, blocks, mandates and standing sweeps are recreated by command. Card authorisations in flight are the hard case and are cut over with the processor |
| Interest and fee state | Accrued-not-capitalised interest, period-to-date averages, fee counters, arrears days and loan schedules are loaded as opening state on the feature blocks, with the legacy figure stored for comparison |
| History | Not replayed as postings. Legacy transactions load into the archive tier as read-only history behind the same query API, flagged as migrated; the transaction feed loads it from there like any other history. Statements already issued are kept as documents |
| Dormancy and retention clocks | Original dates are carried; a migration must not reset them |

: What a migration carries over {#tbl-migration .stack}

A migrated account has no value-dated history before its opening transaction, so the oldest value date it accepts is the migration date. A correction that concerns an earlier day is computed by hand from the legacy records and posted as an adjustment.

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
