# Banking terms

The words of the domain: what each means in a bank, why it matters, and where this repository has it or which step brings it. `technical-concepts.md` holds the engineering ideas a system that holds money needs (idempotency, dual writes, the hash chain); the book holds the design; the discussions (`discussions/`) hold the questions behind both.

Code is cited by path and name, not by line. Add a term when work brings it up, and correct an entry in the change that makes it untrue.

## Accounts and balances

### Double entry

**What.** Money never changes in one place only. A transaction is a set of postings, each a debit or a credit of one account, and the debits equal the credits per asset and per legal entity. The balances of a whole book therefore sum to zero.

**Why.** If a balance were a number that commands add to and subtract from, money could appear or vanish through a bug and nothing would show it. With double entry any break is detectable.

**Here.**
- `ledger/internal/posting`: `validate` nets the postings per (entity, asset) and rejects with `unbalanced`.
- A posting carries a positive amount and a direction (`D` or `C`), never a signed amount: a sign convention is the classic source of inverted bookings.
- `ledger/internal/monitor`: `Balanced` checks the same over stored data, per transaction and per book.
- `TestPropLedgerMatchesModel` (`ledger/internal/api/prop_test.go`) runs random command sequences against an in-memory model.

### Debit, credit and the normal side

**What.** From the bank's view a customer deposit is money it owes: a liability, which grows by credits. A loan is money owed to it: an asset, which grows by debits. Each account has a normal side, the side its balance is expected on: credit for deposits, income and the bank's payables; debit for loans, receivables, expenses and the bank's own money at other banks.

**Why.** The normal side decides which check applies. A deposit must not go below its floor; a loan component must not be paid into credit.

**Here.** Booked is credits minus debits on every account. Core sets the normal side and whether the account is checked when it opens it (ch. 2): a checked credit-normal account refuses a debit that leaves `available` below its floor (C22); a checked debit-normal one refuses a credit that takes booked above zero (C165). Internal accounts such as nostro mirrors, income and suspense are unchecked and watched by reconciliation.

### Contract and balances

**What.** What the customer calls "my account" is a contract: an owner, a product, an IBAN, a state. Behind it may stand several balances, each with a role. A loan has principal, principal due, interest due, fees due and penalty interest; a current account has its main balance and could have a receivable for shortfalls (disc. 2).

**Why.** Each balance gets the rule that fits it (limit, normal side, holds), and moving money between them is a posting the ledger's invariants cover. Keeping one balance and the split in a side table lets the split drift from the money (book D14). The cost: no ledger check spans two balances, totals are a view Core builds, and a contract closes only when all its balances can.

**Here.** Core's account is the contract; the Ledger's account is a balance and knows no contract. `account_ledger_accounts` maps (account, role) to a Ledger account; a current account has only `main` today. Loans (step 9) bring the other roles.

### Internal accounts and the general ledger

**What.** Accounts that belong to the bank, not a customer:
- **Nostro**: the bank's money at another bank, a central bank or a scheme; the bank keeps a mirror and reconciles it against their statement.
- **Vostro**: another bank's money held here; a customer account with a bank as owner.
- **Settlement or clearing**: payments accepted for or from a rail and not yet settled; returns to zero each cycle.
- **Transit**: money between two of the bank's own accounts.
- **Suspense**: items that cannot be applied yet (below).
- **Income and expense**: fees earned, interest paid.

The **general ledger** (GL) is the bank's accounting book, organised by a chart of accounts. It sums the core's postings by GL code into the financial statements; it does not hold customer accounts.

**Here.** Internal accounts per code, asset and entity (`internal_accounts`); every leg of a posting rule names a GL code (`posting_rule_legs`, C53). The warehouse feed to the GL is step 4.

### Booked, pending, reserved, available

**What.** An account has more than one figure:
- **booked**: the sum of postings;
- **pending debit**: open authorisation holds;
- **reserved**: open holds of kind earmark, seizure or collateral;
- **credit limit**: the arranged overdraft;
- **available** = booked − pending debit − reserved + credit limit, what may be spent.

**Why.** A card authorisation promises money that is not paid yet. If only booked money counted, the customer could spend it twice before the capture arrives.

**Here.**
- `Balance` in `api/proto/cbs/ledger/v1/ledger.proto`; `ledger/internal/accounts`: `Available` and `Short`. The check rejects only a change that lowers `available` and leaves it below the floor, so a credit to an overdrawn account is never refused (C22).
- `pending_credit` counts open incoming holds and is not part of available.
- `TestConcurrentSpend`, `TestConcurrentClientsKeepAvailable`: parallel debits never take `available` below the floor.

### Hold

**What.** A reservation of an amount on an account without a posting. It ends by capture (a posting, in part or in full), release, or, for an authorisation only, expiry. Kinds:
- **authorisation**: a card payment or a transfer out in flight; expires;
- **earmark**: money set aside by the bank, for example during a recall;
- **seizure**: money held for a creditor under a court order; no expiry;
- **collateral**: money pledged for a loan;
- **incoming**: a credit announced but not booked; reserves nothing.

**Why.** Money promised must not be spent twice, and money the bank must keep for someone else must not be spent at all.

**Here.** `ledger/internal/holds` (`Create`, `Adjust`, `Release`, `Shift`); `CreateHold`, `CaptureHold`, `ReleaseHold` in Core; kinds and their balances: R3.

### Sweep flag

**What.** A setting on an account that names one of its holds: every net credit to the account raises that hold by the credit, in the same transaction that books it. Core then lowers the hold to what must stay reserved.

**Why.** Without it a credit is spendable from the moment it is booked until something raises the hold, and every path that credits the account (rails, returns, interest, corrections) would have to remember to raise it. With it the ledger catches every credit; a late or missed step only keeps the customer's money locked too long, never lets reserved money be spent. Used for a full freeze and for seizures.

**Here.** `sweep_hold_id` and `open_sweep_hold` in `SetAccountConstraintsRequest` (`ledger.proto`); `FreezeAccount` in Core uses it (C173).

### Overdraft: arranged and technical

**What.** An **arranged** overdraft is a credit line agreed with the customer: a limit, a rate, fees. A **technical** (unarranged) overdraft is a debit balance beyond the limit that nobody asked for: the bank had to pay something the customer could not cover, such as a card clearing after the authorisation expired or a fee charged whatever the balance. It usually costs more, and a balance never repaid moves to collections.

**Why.** The first is a credit decision made in advance; the second is a consequence the product has to price and the bank has to recover.

**Here.** `SetOverdraftLimit` sets the limit, which the Ledger reads as `credit_limit`. `OVERDRAW_FORCE` books past the floor and is used by the fee's `overdraw` option only (D54). Who may force and when: disc. 1, G216.

### Receivable

**What.** Money owed to the bank: a debit-normal balance. A loan's components are receivables; so is a shortfall the bank paid for a customer, kept apart from the customer's main balance.

**Why.** Kept apart, it can be priced, collected and written off on its own, and it does not mix with money a court has given to someone else (disc. 2).

**Here.** Not built. Disc. 2 proposes a `receivable` role per account, opened on first need.

## Time

### Booked at, business date, value date

**What.** "When did this happen" has three answers in a bank:
- **booked at**: the wall clock at the write; for audit and order only;
- **business date**: the accounting day, which moves when the day is closed, not at midnight; reports and the general ledger use it;
- **value date**: the day the money counts from for interest; may lie before (back value) or after the business date.

A **cut-off** is the time of day after which a payment counts for the next business date; a **calendar** says which days are business days.

**Why.** A payment arriving at 23:59:59 on a Saturday shows all three apart, and interest, statements and the accounting period each need the right one.

**Here.**
- `postings` in `ledger/db/migrations/00001_schema.sql` has all three.
- `ledger/internal/dayclose`: `Close` takes the calendar lock exclusively, so no posting commits with a date that is already closed (D13). `TestCloseDayRacesPostings` is the check.
- Core's calendar has a cut-off, a zone and holidays (C91).

## Payments

### Rail and scheme

**What.** A **scheme** is the rulebook between banks for one kind of payment (SEPA credit transfer, SEPA instant, a card scheme): formats, deadlines, reason codes, who is liable. A **rail** is the connection the bank uses to take part. The rail adapter speaks the scheme and drives the core with generic commands.

**Here.** The core knows no scheme (ch. 4, ch. 9). `gateway/internal/adapters/simrail` is a simulated scheme.

### Authorisation, capture, clearing, settlement

**What.** For a card: the **authorisation** asks the issuer whether the payment may happen and becomes a hold; **clearing** is the merchant's bank presenting the payment, which captures the hold (possibly for another amount, later, or with no authorisation at all); **settlement** is the money actually moving between the banks, usually netted per day. A transfer out follows the same shape: hold, capture when the rail accepts, settlement account to nostro when the scheme settles.

**Here.** `CreateHold` and `CaptureHold`; the simulated rail's `hold`, `accept` and settlement steps. A card processor is F3 (G194).

### Reject, return, recall, reversal

**What.** Ways a payment is undone, each different in the books:
- **reject**: refused before settlement; the hold is released, or what was captured is credited back as a new transaction;
- **return**: sent back after settlement by the receiving bank, with a reason code; a new credit;
- **recall**: the sender asks for the money back; no posting until a case decides;
- **reversal**: the original was wrong in the books, by the bank's error; the only one that cancels a transaction.

**Why.** Only a reversal says the original was wrong. The others are new facts that answer it, and the chain from original to answer must stay queryable.

**Here.** Ledger `ReverseTransaction`; the simulated rail's `undo` (release or `SIMRAIL_RETURN`); `answers_ref` in `PaymentDetails`. Recall is not built.

### Direct debit and mandate

**What.** A payment pulled by the creditor from the debtor's account under a **mandate** the debtor signed. The debtor's bank may return it within the scheme's window, for example for insufficient funds (SEPA reason AM04); the debtor may ask for a refund for weeks afterwards.

**Here.** Not built (G217).

### Chargeback

**What.** A card holder disputes a payment through the issuer; the scheme moves the money back from the merchant's bank in stages, each of which can be contested.

**Here.** Not built (ch. 9; card processor F3).

### Forced posting and scheme liability

**What.** Some debits the bank must pay whether or not the customer has the money: a card clearing the issuer must honour, a direct debit past its return window. The scheme decides who is liable; the bank books the debit even if it overdraws the account.

**Why.** Refusing it in the books does not undo the money the scheme has already moved; it only hides where it went.

**Here.** Disc. 1: the rail decides, bounded by the transaction type; Ledger `OVERDRAW_FORCE` (D54).

### Suspense

**What.** An internal account for money that cannot be applied: a payment for a closed or unknown account, or one screening has stopped. Each item is tracked until it is applied to an account or returned.

**Why.** The bank has the money; it can be neither booked to the customer nor dropped. A suspense balance that is not zero is a to-do list with an owner.

**Here.** `core/internal/suspense`: an item is opened, then cleared to an account or returned, under maker-checker.

## Lending

### Principal and its components

**What.** The **principal** is the amount lent and not yet repaid. As instalments fall due, parts move to **principal due**, and interest and fees accrue into **interest due** and **fees due**; overdue amounts may earn **penalty interest**. Each is a separate debit-normal balance under the one loan contract.

**Here.** Step 9; book D14, ch. 9.

### Accrual and capitalisation

**What.** **Accrual** computes interest each day by a day-count convention (actual/365, 30/360) and records what has been earned but not paid. **Capitalisation** books it: credited to a savings account, or debited from the customer for a loan or an overdraft.

**Here.** Step 5. An accrued amount is a Core record until capitalised, not a posting (ch. 7).

### Allocation

**What.** The order in which a repayment pays the components: typically fees, then interest, then principal due, then principal. Often fixed by law or contract.

**Here.** Step 9: one transaction splits the repayment across the component balances (ch. 9).

## Restrictions and legal orders

### Block and freeze

**What.** A **block** stops debits, credits or both. A **freeze** blocks debits and keeps every new credit in a hold, for a sanctions hit or suspected fraud; the money stays on the account.

**Here.** `BlockAccount`, `FreezeAccount` (sweep flag), each with maker-checker.

### Seizure

**What.** A court or authority orders the bank, as third-party debtor, to hold a customer's money for a creditor (garnishment, Pfändung). The order names a debtor; the bank holds up to the claim and pays out after a waiting period. Several orders rank by time of service.

**Here.** Step 6: seizure block, seizure hold with the sweep flag (ch. 2).

### Protected account (P-Konto) and allowance

**What.** A German current account that protects a monthly allowance from seizure; above it, money goes to the creditor. Not a spending limit: the part of the balance the law keeps at the customer's disposal. Unused allowance carries over for a limited time; certificates raise it.

**Here.** Step 6, as parameters of the seizure block (disc. 2).

### Basiskonto

**What.** A basic payment account every consumer in the EU has a right to (in Germany under the Zahlungskontengesetz). The bank may refuse or end it only for reasons the law lists.

**Here.** Not modelled; relevant to closing a P-Konto (disc. 2).

## People and control

### Parties and signers

**What.** A party is a person or a company the bank deals with. A company cannot walk into a branch: somebody acts for it, and the bank is liable if that somebody had no right to. The law also treats a consumer and a company differently in what a product may charge, what must be disclosed and what is guaranteed.

**Rule here.** The system knows whether a party is a natural or a legal person and nothing more about it. A product says which kinds may own it. Only natural persons sign, each through a role on the account, and the signing rule says who signs alone and who together. A rule nobody can fulfil would lock the money in, so it is refused when it is made.

**Here.** `parties.kind`, fixed by `Put` in `core/db/queries/parties`; `product_versions.owner_kinds`; both checked in `check` (`core/internal/api/lifecycle.go`) (C182). The rule and its signers: `core/internal/api/signing.go` (C183), `TestSigningRule`, `TestSigningAtOpening`. Nothing asks for a signature yet (G209).

### Maker-checker

**What.** The four-eyes principle: a sensitive command is requested by one person and takes effect only when a different person approves it. Where a system decides cases by rules (straight-through processing, as for most account openings), the second person checks the rules instead of each case: changing them needs maker-checker, each decision keeps its inputs and rule version, and a sample is reviewed afterwards.

**Why.** One person, or one stolen login, must not be able to move money or change a product alone.

**Here.** `core/internal/approvals`: the maker's command is stored as a pending command and changes nothing (C77). The decider must not be the maker: `own_request` in `core/internal/api/lifecycle.go` and a CHECK in the schema (C79). An opening by the onboarding service runs at once (C179).
