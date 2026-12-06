# 2. The protected account (P-Konto) and a forced card debit

Date: 2026-12-06. Status: proposed (gap G219 recorded; book and roadmap unchanged). Builds on disc. 1.

## Question

A customer has a German Pfändungsschutzkonto under a seizure, and a card clearing arrives that cannot be refused but exceeds what the customer may still spend. What happens, where is the money taken from, how does the bank get it back, and may the account stay open? Would a real core hold P-Konto logic at all, and where would it live?

## Short answer

The bank pays the scheme from its own money. The part the customer still has free comes from the account; the rest is booked to a receivable that belongs to the same account, never taken from the money held for the creditor and never collected from protected credits. The bank recovers it only voluntarily, after the seizure ends, or through collections, and often writes it off. The debt alone does not close the account. A real German core does compute the protected amount, because it must be consistent with every posting; here it is a generic seizure block in Core with German parameters, built on the Ledger's seizure hold and sweep flag.

## How a bank does it

The legal points are the user's and Claude's understanding, not legal advice, and need review (see Open).

- **What a P-Konto is.** A current account of an individual that protects a monthly amount (the Grundfreibetrag, set by law and adjusted each July) from seizure. Any customer may have one account converted; one per person. It matters only once a seizure order is served: from then on, money above the unused allowance of the month is held for the creditor and paid out after a waiting period. Unused allowance carries over for up to three months; certificates raise it for dependants and certain benefits.
- **It is not a spending limit.** The bank did not choose it; it is the part of the balance the law keeps at the customer's disposal.
- **A forced card debit.** The bank has settled with the scheme from its own money and has a claim on the customer for the part not covered.
- **Two prohibitions.** The bank may not cover its claim from the money held under the order: a claim that arises after the seizure cannot be set off against the seized balance (§ 392 BGB), and doing so would leave the bank owing the creditor the same amount again. Nor may it set its claims off against protected credits (§ 901 ZPO; exceptions such as account fees to be checked).
- **Recovery.** The customer may repay voluntarily from protected money (an instalment plan, a standing order); after the order ends the claim is ordinary; otherwise collections or write-off. Banks prevent most cases by authorising P-Konto cards online only; late clearing after a hold has expired remains.
- **Closure.** A current account can usually be ended with two months' notice (§ 675h BGB, the bank's terms). A Basiskonto (Zahlungskontengesetz) only for the reasons the law lists, and whether such a debt is one is doubtful. Many P-Konto holders have a Basiskonto.
- **Where real systems put it.** German cores compute the protected amount themselves; international cores add it through a localisation or a module tightly coupled to the core. It is never a downstream system, since every credit and debit changes it.

## Conclusions

1. **The mechanism is in the core, the jurisdiction is in parameters.** As ch. 1 and ch. 4 already say: the Ledger gives a seizure hold without expiry, the sweep flag and the funds check; Core's seizure block holds orders by rank, the reserve, payout after a waiting period and an allowance per period; the allowance amount, carry-over, waiting period and increases are parameters per jurisdiction. "P-Konto" is one set of them; no code is named after it. Receiving court orders stays with a legal-orders plugin, which calls Core's command API.
2. **A feature block in Core, not a pre-commit hook.** A hook is out of process, can only allow, refuse or divert, and has a fail-open policy; the protected amount must never fail open and needs to compute splits and move holds. The seizure block uses the block hooks of ch. 4:

   | Block hook | What the seizure block does |
   | --- | --- |
   | before posting | A forced debit on an account under an order: split into the free part and the receivable |
   | after posting | A credit was swept: recompute the reserve, lower the hold to it |
   | on schedule | Month start: reset the allowance and recompute; after the waiting period: pay out to the creditor |
   | on close | An active order keeps the closure pending (ch. 9) |

3. **The sweep is what makes it safe.** Every credit, from any source, goes into the seizure hold in the transaction that books it; Core only ever lowers the hold afterwards. Without it every credit path (rails, returns, interest, suspense clearing, adjustments) would have to raise the hold itself, and one forgotten path or a crash between posting and raising would let the customer spend the creditor's money. With it, a late or missed step locks the customer's money a little too long and never loses the creditor's.
4. **A debit never lowers the reserve.** Only a payout, a lifted order or a higher allowance does. The book's formula, reserve = min(claim, max(0, booked − allowance left)), assumes that spending lowers booked and allowance alike; a forced debit beyond the allowance lowers only booked, so the formula would release the creditor's money to cover the bank's claim. Example, allowance 1,500, claim 5,000: salary 2,000, hold 500; spent 1,450; a forced 120 on the account gives booked 430 and a reserve of 380, releasing 120 of seized money.
5. **A forced debit under an order splits.** One Ledger transaction of three legs: debit the account for what is free of the allowance (the customer authorised the payment, so this is executing it, not a set-off), debit the account's receivable for the rest, credit card settlement for the whole. The account leg is checked normally, so a concurrent debit makes the Ledger refuse and Core compute again. The seizure hold is untouched.
6. **The receivable is a second balance of the same account.** A Core account (the contract: owner, product, IBAN, state) maps to Ledger accounts (balances) by role in `account_ledger_accounts` (D14). Next to `main` comes `receivable`: debit-normal and checked, so it is never credited past zero (C165), with a receivables GL code so the general ledger sees the total. It is a ledger account and not a GL account because it is a claim on one customer, with its own balance, statement, fees and collections. The block finds it by the account and the role; the caller names only the account.
7. **The receivable is opened on first need**, as a step of the forced debit's intent under a fixed key (`receivable:<account id>`), so recovery repeats it safely. Most accounts never need one.
8. **The rule is generic.** "A forced debit never takes money under a seizure hold; a shortfall goes to the receivable" holds for any seizure in any jurisdiction, and for a full freeze. Disc. 1 left the receivable as an open product term; under a seizure it is required.
9. **The product says what follows** a receivable: a fee, a notice, voluntary repayment, the days before collections. The account closes with its balance at zero; the receivable outlives it like any claim.

Example month with everything in place, allowance 1,500, claim 5,000:

1. The customer has the account converted: its seizure block gets the German parameters. Nothing else changes.
2. `RegisterSeizure` (maker-checker) from the legal-orders plugin: the order is stored, a seizure hold opened, the sweep flag set, the reserve computed.
3. Salary 2,000 is booked and swept into the hold; Core lowers the hold to the reserve, 500. Available is 1,500.
4. The customer spends from the 1,500; the hold stays 500.
5. A forced card clearing of 120 with 50 free: 50 from the account, 70 to the receivable, 120 to card settlement.
6. After the waiting period the scheduler captures the hold and pays 500 to the creditor; the claim left is 4,500.
7. Month start: the allowance resets, carry-over is added, the reserve is computed again.
8. The claim is paid or the order lifted: the hold is released, the sweep flag removed, the receivable becomes an ordinary claim.

## What it means for CBS

**Today.**

- No feature blocks: one hand-written product (`core/internal/products/currentaccount`, run by `core/internal/api/fees.go`). The block interface and the seizure block are step 6 (`roadmap.md`).
- The sweep exists: `sweep_hold_id` and `open_sweep_hold` in `api/proto/cbs/ledger/v1/ledger.proto`, used by `FreezeAccount`.
- Roles exist: `account_ledger_accounts`; a current account has only `main`.
- No seizure orders, reserve or `seizure.*` events; no card processor (F3) to bring forced card debits.
- Book ch. 2 has the reserve formula of conclusion 4 (G219).

**To change, once agreed.**

- Book ch. 2: the reserve rule (a debit never lowers it) and the split of a forced debit under a seizure hold; the receivable role. Ch. 4: the seizure block as the worked example of the block hooks.
- `decisions.md`: an L-question on § 392 BGB, § 901 ZPO and terminating a Basiskonto; why the receivable is a role and opened on first need.
- Roadmap step 6: the block interface with before and after posting, the seizure block with the receivable split; tests with a forced card clearing from F3 on an account under an order.

## Open

- The legal review above: set-off rules and their exceptions, carry-over and waiting period, Basiskonto termination.
- Whether the allowance is computed per calendar month in the bank's time zone or the business date of the asset.
- A joint account under a seizure (the attachable share) and one person with a P-Konto at several banks (the plugin's matter).
- Whether a forced debit without any order should split too, or stay on `main` as a technical overdraft (disc. 1).

## Since
