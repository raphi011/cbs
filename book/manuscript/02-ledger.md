# The ledger {#ch-ledger}

## Ledger model

Five entities: asset, ledger account, transaction, posting, hold. A transaction is an atomic set of postings; a posting debits or credits one account in that account's asset.

Invariants the ledger enforces and nothing can configure away:

1. Per transaction, legal entity and asset, debits equal credits.
2. Postings are immutable. A correction is a reversing transaction that references the original.
3. Each transaction carries a caller-supplied idempotency key, unique per tenant within the idempotency window. A replay returns the original result.
4. Balance constraints are checked in the same database transaction as the posting.
5. Each account has a gapless sequence number per posting, so any balance can be recomputed and proven.

Other decisions:

- **One account type.** Customer accounts and internal accounts (nostro, suspense, fee income, FX position, custody mirror) are the same thing with different flags. No special path for internal money.
- **One sign, two checks.** Booked is credits minus debits on every account, the view of what the bank owes. Each account has a normal side and is checked or unchecked, set by Core at opening. A checked credit-normal account (a deposit) rejects a debit that takes available below zero. A checked debit-normal account (a loan component, a receivable) rejects a credit that takes booked above zero, and its limit bounds how far a debit may take it. An unchecked account (nostro mirror, position, income, expense, suspense) takes any posting; its balance is watched by reconciliation, not by the posting path.
- **Several balances per account.** Booked, pending debit, reserved, pending credit. Available = booked - pending debit - reserved + limit. All updated atomically with postings and also derivable from them.
- **Two-phase movement.** Hold, then capture or release. Authorisation holds expire; seizure and earmark holds do not. Cards, outgoing payments and crypto withdrawals all use it.
- **Three times on every posting.** Booking time (the system clock, for audit and order), business date (the accounting day of the asset's calendar, which moves at day close, not at midnight) and value date (the day the money counts from for interest). Back-valued postings are allowed and emit an event so Core can recompute interest.
- **Opaque metadata.** Transaction type code, external references, correlation id. The ledger stores it and does not interpret it, but every field has a declared type and data classification.
- **Storage.** PostgreSQL (D1): one transaction inserts postings and updates balance rows.

## Balances, day close and interest accrual

The ledger stores four numbers per account and derives the rest. End-of-day balances are per-account snapshots cut at a sequence number, and accrual is a daily per-account job that reads them.

**Balance types.**

| Balance | Definition | Held in | Used for |
| --- | --- | --- | --- |
| Booked | Sum of all posted entries | Ledger, stored | The legal balance; statements |
| Pending debits | Sum of open authorisation holds and outgoing payments in flight | Ledger, stored | Available calculation |
| Reserved | Sum of open holds of kind earmark, seizure or collateral | Ledger, stored | Available calculation; shown to the customer with a reason |
| Pending credits | Sum of open holds of kind incoming: funds detected but not booked, for example unconfirmed crypto deposits | Ledger, stored | Display only; never spendable |
| Limit | Overdraft or credit line | Ledger, set by Core | Available calculation. A parameter, not a balance |
| Available | Booked - pending debits - reserved + limit | Ledger, derived | Checked atomically on every debit of a checked account |
| Value-dated | Sum of entries with value date on or before calendar day D | Ledger, daily snapshot | Interest |
| Closing (end of day) | Booked balance at the calendar's cut-off for day D | Ledger, daily snapshot | Statements, GL, reporting |
| Accrued interest | Earned or owed but not yet posted to the account | Core | Payoff and closing figures; never spendable |
| Average and minimum | Computed over daily snapshots for a period | Core, derived | Fee waivers, rate tiers |

: Balance types {#tbl-balances .stack}

**Day close.**

- A business date belongs to a calendar, and a calendar belongs to an asset or tenant. EUR follows a banking calendar with a cut-off time. A crypto asset closes every day at 00:00 UTC with no holidays.
- Core owns calendars and sends the ledger a close-day command per calendar. Nothing stops at cut-off. Per account, the ledger records the last sequence number of day D and assigns later postings to the next business date.
- The business date is read once per transaction and asset, under the calendar's lock. All postings of one transaction in one asset carry the same business date, so the movements of a day balance. Two assets in one transaction may carry different dates.
- Snapshot rows are written only for accounts with activity that day. Others carry the previous row forward.
- Each snapshot holds two closing balances: by booking date and by value date. They differ when a posting's value date is not its booking date, for example weekend card settlement.
- `business_day.closed` is emitted by Core per calendar, carrying the ledger's control totals per asset. The warehouse reconciles against it.

**Back-valued postings after close.** The booking-date snapshot for a closed day never changes; the posting belongs to today. The value-date snapshots from the value date forward are re-versioned, with old versions kept. The ledger emits `balance.value_dated_changed` with the earliest affected date.

**Interest accrual.**

$$\text{accrual}_D = \text{balance}_D \times \text{rate}_D \times \frac{\text{days}}{\text{basis}}$$

Here D is a calendar day, the balance is the value-dated balance at the end of D, the rate is that day's annual rate, days is what the day-count convention gives for D (1 under actual/365), and basis is the day-count basis, for example 365.

- One accrual record per account per calendar day. The job runs per business date, after that account's calendar closes, and is idempotent on account and date; missed days are caught up in order.
- The close before non-business days accrues those days too, one record each, from the balance at close. That keeps the cost in the period it belongs to when a month ends on a weekend. A posting value-dated on one of those days, such as an instant payment on a Saturday, changes that day's value-dated balance and goes through the recalculation below.
- Inputs: value-dated closing balance, the rate from the pinned product version (fixed, tiered, or reference rate plus margin), and the day-count convention, for example actual/365 or 30/360. All are configuration.
- Each day is computed with that day's balance and rate. Tier changes, rate changes and negative rates need no special case.
- Accruals are kept unrounded at higher precision than the asset scale. Example: 10,000.00 EUR at 2.00% actual/365 accrues 0.547945 per day and capitalises 16.44 after 30 days.

**Where accruals are booked.**

1. Core keeps one accrual record per account per day. This is the detail and the audit trail.
2. The ledger gets one aggregated posting per product, asset and day between interest expense and interest payable. Its amount is the sum of the open accrual records, rounded to the asset's scale, minus what interest payable already holds. This puts the cost in the right accounting period without doubling ledger volume.
3. At capitalisation, one transaction per account moves the rounded amount from interest payable to the customer, with the tax withholding posting in the same transaction. The rounding remainder stays in the open accrual records and carries into the next period.
4. A daily control checks that the sum of open accrual records, rounded to the asset's scale, equals the interest payable balance. The check is exact: the daily posting brings payable to the rounded sum, and a capitalisation lowers both by the same whole amount.

Loans and overdrafts mirror this with interest receivable, and the customer is debited at capitalisation.

**Recalculation.** On `balance.value_dated_changed`, Core recomputes accruals from the affected date and writes correction records that reference the originals. If the period was already capitalised, the difference is posted to the customer as an adjustment with a reference to the original.

## Holds, seizures, limits and protected accounts

Four different mechanisms restrict what a customer can spend. The ledger offers three small primitives; Core's feature blocks combine them into the legal behaviour.

**Ledger primitives.**

1. **Hold.** Reserves an amount on one account. Fields: kind (authorisation, earmark, seizure, collateral, incoming), amount, optional expiry, rank, reason, external reference, creator. The external reference is the rail's own id for the hold, such as the card processor's authorisation id; the rail keeps the details behind it. Operations: create, adjust, capture in part or in full, release. Creating or raising a hold is checked against available balance like a debit. An incoming hold is the exception: it reserves nothing, counts into pending credits, and its capture is the booked credit.
2. **Account restrictions.** Flags: block debits, block credits, and "sweep credits into hold H".
3. **Limit.** A floor on available balance.

[](#fig-hold-lifecycle) shows the life of a hold. Creating it is checked like a debit. While open it can be adjusted. It ends in exactly one of three ways: captured into a posting, in part or in full; released; or expired, which applies to authorisation holds only.

![The life of a hold. Expiry applies to authorisation holds only.](figures/hold-lifecycle.png){#fig-hold-lifecycle width=84% alt="State diagram. A hold is created and open. From open it can be adjusted and stay open, or end as captured, released or expired."}

The sweep flag exists for one reason. Without it, a credit is spendable for the instant between posting and Core raising the reserve. With it, incoming money is locked in the same transaction and Core then releases what the customer is entitled to. The failure mode is money locked too long, never money gone.

**How each restriction is built.**

| Restriction | Example | Built from |
| --- | --- | --- |
| Authorisation hold | Card payment, outgoing transfer in flight | Hold with expiry; captured or released by the rail adapter |
| Balance limit | Overdraft line | Ledger limit |
| Velocity limit | 1,000 per day at ATMs, 5,000 per month outgoing | Counters in Core's limits block, checked and incremented in the same Core transaction that records the intent; compensated if the ledger rejects |
| Seizure for an amount | Court garnishment for 5,000 | Seizure order in Core plus one seizure hold with no expiry, plus the sweep flag |
| Full freeze | Sanctions hit, suspected fraud | Block debits, and sweep credits into a freeze hold with no expiry; no payout. Credits still book, so frozen money is on the account and not in suspense. Block credits is added only where the order says so |
| Insolvency or death | Administrator or heirs take control | Block debits, then change of party roles |
| Protected allowance | German seizure-protected account | Seizure block with a monthly allowance, described below |

: How each spending restriction is built {#tbl-restrictions .stack}

**Seizure orders.**

- An order names a debtor, not an account. A legal-orders plugin receives it, finds the debtor's accounts through party roles, and sends one `register seizure` command per account. Spreading one claim over several accounts is the plugin's job.
- Core stores per account: creditor, claim amount, remaining amount, authority reference, document hash, time of service, rank, status.
- Several creditors on one account are ranked by time of service. There is one seizure hold per account; payout serves rank 1 until satisfied, then rank 2.
- A claim can exceed the balance. The hold is created for the smaller of the remaining claim and the available balance, and each swept credit raises it. The order stays active and catches future credits through the sweep flag until the remaining amount is zero or the order is lifted.
- Authorisation holds that existed before the order keep priority, because those payments are already committed.
- Payout is a normal transaction: capture from the seizure hold, credit the creditor through a payment rail, after the waiting period the jurisdiction sets.
- Joint accounts follow jurisdiction rules about whose share is attachable. That is a parameter of the seizure block, not ledger logic.
- Registering, changing and lifting an order needs maker-checker. Events: `seizure.registered`, `seizure.reserve_changed`, `seizure.paid_out`, `seizure.lifted`.

**Protected accounts (German P-Konto as the worked case).** This is not a spending limit. It is a guaranteed disposable amount per calendar month that seizures cannot touch. The seizure block keeps the reserve at:

$$\begin{aligned}\text{reserve} = \min(&\text{remaining claim},\\ &\max(0,\ \text{booked} - \text{allowance left}))\end{aligned}$$

In words: reserve everything above the allowance still unused this month, but never more than what is left of the claim.

It recomputes on every credit, at month start, and when the allowance changes. Spending lowers booked balance and remaining allowance by the same amount, so the reserve does not move.

[](#fig-protected) shows the cycle. A credit is swept into the seizure hold in the same transaction. Core then recomputes the reserve and releases whatever exceeds it, so the customer can spend the allowance. After the waiting period the reserve is paid to the creditor. At the start of each month the allowance resets and the reserve is computed again.

![The reserve cycle on a protected account. The dashed line is the monthly reset.](figures/protected.png){#fig-protected width=84% alt="Flow chart. A credit arrives and is swept into the seizure hold. Core recomputes the reserve and releases the amount above it. The customer spends from the allowance. After the waiting period the reserve is paid out to the creditor. Each month the allowance resets and the reserve is recomputed."}

Illustrative month, allowance 1,500, claim 5,000:

| Step | Booked | Allowance | Hold | Available |
| --- | --- | --- | --- | --- |
| Month start | 400 | 1,500 | 0 | 400 |
| Salary 2,300 arrives, swept into hold | 2,700 | 1,500 | 2,300 | 400 |
| Core recomputes, releases 1,100 | 2,700 | 1,500 | 1,200 | 1,500 |
| Customer spends 600 | 2,100 | 900 | 1,200 | 900 |
| Payout of 1,200 to creditor | 900 | 900 | 0 | 900 |

: A month on a protected account, allowance 1,500, claim 5,000 {#tbl-protected .keep}

After payout the remaining claim is 3,800 and the order stays active.

- The allowance amount, its increases for dependants, the carry-over of unused allowance into later months and the payout waiting period are reference data and block parameters. They change by law, so none is hard-coded.
- The protection flag and any court-certified higher allowance are set by a back-office command with a document reference.
- The customer app shows available balance from the ledger plus the reason for the reserve.

The German rules here are from memory and need review by someone who knows the current law before anything is built on them.
