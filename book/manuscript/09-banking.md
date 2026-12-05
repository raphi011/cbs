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
- Amounts below what can be paid out (a network's minimum withdrawal, common with crypto, or a scheme's minimum) stay behind. The product states whether they are waived to income or donated, and the customer agrees to that at opening.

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

**Natural and legal persons.** A party is a natural person or a legal person. Core holds the kind next to the id, because two things it decides depend on it; everything else about the party stays in the customer master.

- The customer master makes a party known to Core with its kind and the status of its identity check. A party is known before it gets an account or a role, and its kind never changes: a sole trader who incorporates is a new party.
- A product version names the kinds of party that may own its accounts, and an opening for another kind is rejected. Consumer protection, pricing rules and the deposit guarantee attach to the product, so a company on a consumer product, or a consumer on a business one, is a legal fault and not a data fault.
- Only a natural person signs. A legal person owns an account, holds it jointly or is its beneficiary; it acts through the natural persons who are its signatories.
- A party signs for an account if its role there carries a signing class, A or B. An owner may have none: a company, or a minor whose guardian signs.
- An account has a signing rule, a list of clauses. A clause names classes, how many parties of those classes sign together, and optionally the amount up to which it holds: "one of A up to 10,000; two of A or B". A command is signed when one clause is met. One clause has no amount, so every amount can be signed, and the amount is the command's own: a sum per day is a velocity limit.
- The product version gives the default: a consumer account opens with "one of A" and its owner as A. A product without a default, as for companies, is opened with its signers and the rule from the mandate.
- The rule is the account's own, kept as versions, and a change needs a checker and emits `account.signing_rule_changed`. A new product version changes no existing account's rule. The signers an account has can always fulfil its rule: a role change that would leave a clause without enough signers is refused.
- A channel names the acting party with every command it sends on a customer's behalf. Core checks that party's role and the signing rule in the command path. A command that needs a further signature waits as an approval, the mechanism maker-checker uses, and the acting party is stored with the command.
- A minor's account is a product for natural persons whose signing rule names the guardian. Reaching majority changes the rule and the roles, not the party.

Out of the core: legal form, registration, beneficial owners, the checks on a company and on its representatives, tax status and the deposit guarantee's own eligibility list. Reporting reads them from the customer master and joins on the party id.

## Loans and term deposits

Both are products built on the term and schedule block. Accrual, fees and day close work as for any account. What is new is a schedule that changes over the life of the contract, and rules that decide how one incoming payment is split.

**A loan is one contract and several ledger accounts.** Principal, principal due, interest due, fees due and penalty interest due are separate ledger accounts under one loan, all debit-normal and checked, so none can be overpaid into credit. The alternative, one balance with the split kept in Core, lets the split drift from the balance. With separate accounts the allocation of a repayment is a set of postings, and the ledger invariants cover it. The cost is five ledger accounts per loan, which the capacity targets must include. This is decision D14.

**Schedule.** Core generates the schedule at disbursement from the terms: annuity, linear, bullet, or an interest-only period first. The schedule is a plan, stored as versioned rows; it posts nothing. On each due date the interest accrued for the period moves from interest receivable to interest due, the principal portion moves from principal to principal due in the same transaction, and `instalment.due` is emitted. Core then collects by a product-defined sweep from the nominated repayment account, or waits for an incoming payment. A loan paid out in tranches carries the undrawn amount as a limit on the loan account, not as a balance.

**Allocation.** A repayment is a credit to the loan. The allocation rule splits it across the component accounts inside the same transaction, so the customer never sees an unallocated amount.

- The rule is an ordered list in the product definition. The default: oldest instalment first, and within an instalment fees, then penalty interest, then interest, then principal.
- Consumer credit law may fix the order, and it differs by jurisdiction. That is why it is a parameter, and why it needs legal review per market.
- An amount above what is due is handled as the product states: reduce principal, keep as an advance against the next instalment, or refund.
- A back-valued repayment reruns allocation from its value date and posts the differences today, with references to the original postings. This is the lending form of the recalculation problem in the ledger chapter, and it is part of the allocation design, not an addition.

**Early repayment.** Core answers a settlement quote: principal outstanding, interest accrued to the quoted date, fees due and the early repayment charge, valid until a stated date. A payment that matches an open quote settles the loan and emits `loan.settled`. A partial early repayment produces a new schedule version; the product states whether the instalment falls or the term shortens. The charge comes from the fee block. Legal caps on it are parameters and need review.

**Arrears.** Days past due count from the oldest unpaid instalment, on the business calendar. The overdue amount is what is left in the due accounts after the due date's close, so it is a ledger balance; Core's schedule only says which instalment it belongs to. Penalty interest accrues on it through the daily accrual, at its own rate, into its own account. `instalment.overdue` carries the days and the amount. Dunning, collections and loss staging read these events and stay outside.

**Changing the terms.** A rate reset, a payment holiday, a term extension and a forbearance measure are the same operation: a new schedule version with an effective date and a reason code, emitted as `loan.rescheduled`. Old versions are kept. Adding arrears to the principal is a posting between component accounts. For a variable rate, `reference_rate.changed` triggers the recomputation from the next reset date. Whether to grant a change is a credit decision and stays outside; the forbearance flag travels on the event for reporting.

**Collateral.** The core knows one kind: a collateral hold on a deposit account. Registers of property, vehicles and guarantees belong to a lending plugin.

**Term deposits.** The term and schedule block sets a debit restriction until maturity and records a maturity instruction.

| Topic | Treatment |
| --- | --- |
| Interest | The normal daily accrual. Paid to a nominated account periodically, or capitalised, or paid at maturity, as the product states |
| Maturity instruction | Pay out principal and interest, renew the principal, or renew both. Set at opening and changeable until a cut-off before maturity |
| Maturity date | Adjusted by the calendar's convention when it falls on a non-business day; interest runs to the adjusted date. Emits `term_deposit.matured` |
| Renewal | A new term on the same account, pinned to the product version and rate in force on the maturity date. Emits `term_deposit.renewed`. A retired product falls back to payout |
| Early withdrawal | The product states: not allowed, allowed in full only, or allowed in part above a minimum balance. Emits `term_deposit.broken_early` |
| Penalty | A fee, a number of days of interest forfeited, or a lower rate applied from the start of the term. The last one reuses interest recalculation: correction records against the original accruals, and a debit if interest was already paid |
| Break without penalty | A command with a reason code and maker-checker, for death, a seizure order or hardship. Which reasons qualify is law and product terms |
| Notice accounts | The same block with a rolling notice period. A withdrawal command registers the notice and executes on the date it ends |

: Term deposit treatment {#tbl-term-deposits .stack}

## Account identifiers

The ledger knows an account by an opaque internal id that no customer ever sees. Everything the outside world uses to name an account is an identifier: a row in a registry in Core that points to one account. Every inbound payment starts by resolving one, and the answer decides between a posting and a suspense item.

**The registry is in Core, not in the adapters.** Three reasons. One identifier serves several rails: the same IBAN receives credit transfers, instant payments and direct debits. Its life is tied to the account's: closure, migration and product change all touch it. And resolution has to agree with the account state the posting will meet a moment later. The Ledger stays unaware of identifiers and takes internal ids only.

| Identifier | Issued by | Notes |
| --- | --- | --- |
| IBAN or domestic account number | Core, from a number range per legal entity, with the scheme's check digits | The format and the bank code come from the entity's licence. A tenant without its own bank code gets numbers from a partner institution through a provider port; they land in the same registry |
| Virtual account number | Core or the partner institution | Many identifiers, one account. Used to tell payers or invoices apart; the identifier that matched is stored on the transaction |
| Crypto deposit address | The custody provider, per network, on request | Networks with shared addresses add a memo or tag; address and tag together are the identifier |
| Card or wallet token | The card processor | Core stores the token reference, never the card number |
| Legacy account number | Migration | Kept as an alias so old references and late returns still resolve |

: Kinds of account identifier {#tbl-identifiers .stack}

Proxy lookups, such as a phone number or an email address that stands for an account, are a directory outside the core. The rail resolves the proxy to an account number before it calls the core.

**Rules.**

- Type and value are unique per tenant and point to exactly one account. An account may have many identifiers.
- An identifier is reserved, active or retired. A retired identifier is never issued again, because returns, refunds and old mandates arrive years later. Number ranges are sized for that.
- An identifier outlives product migration. Moving it to another account, for example to the successor of a closed account, is a command with maker-checker. The registry keeps the history, so a late return can be traced to the account the identifier pointed to on the day of the original payment.
- Resolution is a query that returns the account id, its state, the assets it accepts and any credit restriction. The adapter decides from that answer: post, reject at the rail where the scheme allows it, or book to suspense under the reason unknown account or closed account.
- Resolution sits on the inbound path of every rail. It is read-mostly, so the Gateway caches it and invalidates on `account.identifier_assigned` and `account.identifier_retired`.
- The registry holds no names. Checking that a payee name matches an account is a rail plugin that asks the customer master.
- An account number is personal data. It is classified as an account identifier and follows the rules for payment data in the audit chapter.

Whether the tenant issues its own numbers or takes them from a partner follows from the licence (D4) and is open decision D15.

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

![An outgoing payment through the settlement account. The dashed line is a reject before settlement.](figures/payment.png){#fig-payment width=55% alt="Flow diagram. Step one, a hold on the customer account. Step two, when the rail accepts, the amount is captured to the settlement account. Step three, when the scheme settles, it moves to the nostro mirror. A reject before settlement releases the hold or returns the captured amount to the customer."}

**Undoing a payment.** A reversal means the original was wrong in the books. Everything else is a new transaction that references the original.

| Mechanism | Who starts it | Core treatment |
| --- | --- | --- |
| Reject before settlement | Rail or receiving bank | Release the hold. If already captured, a new transaction from the settlement account back to the customer that references the capture. The capture was right when it was booked, so it is not a reversal |
| Return after settlement | Receiving bank | New credit to the sender's account with a return reason; to suspense if the account is closed. Emits `payment.returned` |
| Recall request | Sending bank or customer | No posting. The adapter emits `payment.recall_requested`; a case decides. If accepted, an optional earmark hold, then a new outgoing payment |
| Direct debit refund | Payer, within the scheme's refund period | Debit the creditor's account with back value where the scheme requires it. May overdraw the creditor; the product states the fallback |
| Card chargeback | Cardholder through the issuer | The card plugin emits `chargeback.received` and drives the stages; each stage is a posting between the customer or merchant and a dispute account. Provisional credits are postings, later confirmed or taken back |
| Internal error correction | Bank staff | Reversal with maker-checker |

: Ways to undo a payment {#tbl-undo .stack}

Rules that follow:

- Every payment transaction carries the rail's end-to-end reference and the reference of the transaction it answers. The chain from original to return to re-credit is queryable in the ledger without the rail's database.
- Inbound postings are idempotent on the rail's own reference. A rail file delivered twice posts once. The adapter keeps the references it has seen for as long as the scheme can redeliver, which may be longer than the core's idempotency window; past that window the adapter's record is the guard, not the core's.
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
| Period lock | A lock date per entity. It records that the feed up to that date was delivered and accepted, and Core refuses to rebuild or resend a feed at or before it. No posting can enter a closed business date in any case: back-valued postings carry today's booking date and an old value date | Decides when a period closes and tells the core, which emits `accounting_period.closed` |
| Late adjustments | Post in the open period with a reference to the period they concern | Decides whether to reopen a period in its own books. The core has nothing to reopen |
| Accruals | Interest accruals are daily. Fees earned over time (annual fees, upfront loan fees) are accrued or deferred by the fee block on the same daily mechanism | Other accruals and provisions |
| Year end and P&L rollover | None. Income and expense accounts in the ledger are cumulative and never reset | Closes P&L to retained earnings in its own books |
| Revaluation | Provides position account balances per asset and entity. Posts the revaluation entry when a treasury or finance plugin commands it with a rate set; emits `revaluation.posted` | Owns the method, the rate source and the reporting currency |
| Trial balance | A subledger trial balance per entity and asset for any closed business date, from snapshots | The statutory trial balance |

: Accounting work, core and general ledger {#tbl-accounting .stack}

Back-valued postings are the point where this meets the interest design. The booking-date view never changes after close, so the feed for a closed day is final. The value-date view changes, and affects only interest recalculation, which posts today.

**Legal entities and branches.**

A banking group with several licences may run as one tenant, one legal entity per licence. The Ledger needs no more than the entity on each account; the work is in Core and the Gateway.

- Every ledger account belongs to exactly one entity, and the entity is on every posting and event. Topics stay per tenant: a credential or webhook endpoint may be limited to some entities, and the Gateway drops what it may not see. Both sides see a transaction across entities in full.
- A transfer between customers of two entities is one ledger transaction of four postings: debit the payer, credit A's intercompany payable to B, debit B's intercompany receivable from A, credit the payee. Each entity balances on its own. Settling the intercompany balance is a separate treasury transaction.
- Intercompany accounts are a pair per ordered pair of entities and asset, each naming its counterparty, and accept only the intercompany type codes. They are reconciled daily as mirror pairs; a difference is a break.
- Staff access per entity is checked by Core: a staff member works for a set of entities or for all of them, checked on every command, query and approval. The database separates tenants only. A command that is not about one entity (adding an asset, closing a business day) needs the grant of all: every entity there is today is not the one created tomorrow.
- A party is one id per tenant, and so is its verification status: the group's banks rely on one identity check, and verifying a party activates its pending accounts at each of them.
- An asset has one calendar and one business date, shared by every entity. Country holidays go on a product's calendar and move value dates and fees only.
- A product belongs to one entity. Posting rules and type codes are per tenant; internal accounts, number ranges, period locks, the GL feed and its functional currency are per entity. The ledger still stores native asset amounts only.
- A branch is an attribute of the account in Core, with a registry per entity and a history, carried on account events and the GL feed. It is a reporting dimension, not a balancing unit, and the Ledger does not know it. A branch that local law treats as its own book is an entity.

Two tenants instead of one, sharing nothing, when: one bank's staff must be unable to read the other's data and a check in Core is not accepted; the banks need different business dates for one asset; one bank's data must stay in a country, database or key of its own; one bank must be separable for resolution, sale or exit; or retention, erasure rules or software versions differ. Splitting one tenant later is a migration through the command API. Whether a check in Core, shared KYC, book transfers between two licensed banks and one shared business date are acceptable is a legal question per group.

Adding the entity dimension after go-live would mean rewriting posting rules and the ledger's balancing check, so it is in the first schema, even for a tenant with one entity (D11).

**Crypto in the books.** Customer crypto held in custody may sit on or off the institution's balance sheet depending on the accounting framework and the legal structure of custody. The ledger records the customer claim either way; whether those accounts map to GL codes or to memorandum accounts is GL mapping configuration, and needs an accounting opinion per tenant.
