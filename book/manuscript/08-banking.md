# Banking operations {#ch-banking}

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

: Lifecycle edge cases {#tbl-edge-cases .stack}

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

: Internal accounts behind a rail {#tbl-rail-accounts .stack}

An outgoing payment is: hold on the customer, capture to the settlement account when the rail accepts, settlement account to nostro when the scheme settles. An incoming payment runs the other way. The customer posting and the nostro posting are separate transactions linked by the rail reference, because they happen at different times.

[](#fig-payment) shows those three steps for an outgoing payment, and the way back when the rail rejects it before settlement.

![An outgoing payment through the settlement account. The dashed line is a reject before settlement.](figures/payment.png){#fig-payment width=55% alt="Flow diagram. Step one, a hold on the customer account. Step two, when the rail accepts, the amount is captured to the settlement account. Step three, when the scheme settles, it moves to the nostro mirror. A reject before settlement releases the hold or reverses the capture."}

**Undoing a payment.** A reversal means the original was wrong in the books. Everything else is a new transaction that references the original.

| Mechanism | Who starts it | Core treatment |
| --- | --- | --- |
| Reject before settlement | Rail or receiving bank | Release the hold, or reverse the capture if already captured |
| Return after settlement | Receiving bank | New credit to the sender's account with a return reason; to suspense if the account is closed. Emits `payment.returned` |
| Recall request | Sending bank or customer | No posting. The adapter emits `payment.recall_requested`; a case decides. If accepted, an optional earmark hold, then a new outgoing payment |
| Direct debit refund | Payer, within the scheme's refund period | Debit the creditor's account with back value where the scheme requires it. May overdraw the creditor; the product states the fallback |
| Card chargeback | Cardholder through the issuer | The card plugin emits `chargeback.received` and drives the stages; each stage is a posting between the customer or merchant and a dispute account. Provisional credits are postings, later confirmed or taken back |
| Internal error correction | Bank staff | Reversal with maker-checker |

: Ways to undo a payment {#tbl-undo .stack}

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

: Accounting work, core and general ledger {#tbl-accounting .stack}

Back-valued postings are the point where this meets the interest design. The booking-date view never changes after close, so the feed for a closed day is final. The value-date view changes, and affects only interest recalculation, which posts today.

**Legal entities and branches.**

- A tenant may run several legal entities. Every ledger account belongs to exactly one, and the entity is on every posting and event.
- A transaction that touches two entities must balance per entity and asset. Core adds the intercompany legs from the posting rules: each entity books a receivable or payable against the other. The ledger enforces the per-entity balance as a sixth invariant when more than one entity exists.
- Intercompany accounts are reconciled daily as mirror pairs. A difference is a break.
- A branch is a reporting dimension on the account, not a balancing unit, unless local law treats the branch as its own book. In that case it is modelled as an entity.
- Each entity has a functional currency for the GL feed. The ledger still stores native asset amounts only.

Adding the entity dimension after go-live means rewriting posting rules and touching the ledger's balancing check. It should be in the schema from step 1, even if the first tenant has one entity. That is open decision D11.

**Crypto in the books.** Customer crypto held in custody may sit on or off the institution's balance sheet depending on the accounting framework and the legal structure of custody. The ledger records the customer claim either way; whether those accounts map to GL codes or to memorandum accounts is GL mapping configuration, and needs an accounting opinion per tenant.
