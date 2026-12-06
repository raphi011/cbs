# 1. Overdraft, rejections and who decides

Date: 2026-12-06. Status: proposed (gaps G216 to G218 recorded; book and roadmap unchanged).

## Question

When and how should Core reject a payment that comes from a rail, and when is it the rail's decision to overdraw an account or not? Where are arranged and technical overdraft configured: on the account, the product or elsewhere? With many transaction types, how is each product's set of allowed types configured without forgetting one?

## Short answer

Core refuses on the bank's own facts: the account's state, screening, and the funds check against the floor the product and the account set. Whether a debit is booked although the funds are not there is the rail's call, because only the rail knows whether the scheme lets the bank refuse or the bank must pay anyway. That call is bounded by configuration: the transaction type says whether it may be forced, the product says which types its accounts accept at all, by category and with default deny. Technical overdraft is therefore not a switch on an account or product; it is what a forced posting leaves behind.

## How a bank does it

- **Arranged overdraft** is a credit line agreed with the customer: a limit, a rate, fees. The product offers it within bounds; the limit per account follows a credit decision.
- **Technical (unarranged) overdraft** is a debit balance below the agreed limit that nobody asked for. It happens when the bank must pay something the customer could not cover: a card clearing without an authorisation or after the hold expired, a direct debit past the scheme's return window, a chargeback or refund debiting a merchant, a fee that is charged whatever the balance. It typically costs a higher rate or a fee, and a balance never repaid moves to collections.
- **Scheme liability decides.** Before the bank has committed (a customer's transfer out), it can simply refuse. For an incoming debit the scheme may allow a return within a window (a SEPA direct debit returned with reason AM04, insufficient funds); a card clearing the issuer must honour cannot be refused, so the bank pays and books the debt on the customer. After settlement the money has left, and the only question is where the shortfall is booked.
- **The core knows no scheme.** Scheme rules live in the rail adapters; the core offers generic commands and enforces the books' invariants. A rail that could bypass any check at will would make every adapter bug a way to overdraw accounts, so the bypass is narrow and configured.

## Conclusions

1. **Core always decides, and no rail overrides:** account not found or not active, closing or closed, debits or credits blocked, frozen, asset or entity mismatch, a screening veto (an inbound credit is diverted to suspense instead), a conflicting idempotency key. The answer is synchronous; Core queues nothing.
2. **The funds check is the Ledger's**, atomic with the posting: a deposit account refuses a debit that leaves `available` below its floor, minus the overdraft limit (C22). An arranged overdraft is therefore the product's and the account's business, not the rail's.
3. **The rail decides only whether to force a debit.** By flow:

   | Flow | Who decides |
   | --- | --- |
   | Customer's payment out (hold) | Core refuses with `insufficient_funds`; the rail refuses before sending |
   | Capture of a payment the scheme accepted | Already decided: the hold reserved the funds |
   | Inbound credit to a bad account | Core says why; the rail rejects at the scheme where allowed, else books to suspense |
   | Inbound debit (direct debit, forced card clearing) | The rail: return it to the scheme, or post with force and overdraw |
   | Refund, chargeback, return after settlement | The rail must post; the product says what follows |

4. **Forcing lifts the funds check and nothing else** (D54): a block, a freeze, a closure and the debit-normal check (C165) still refuse.
5. **Forcing is allowed per transaction type, not per call.** A type's definition says whether it may be forced, because whether the bank owes the money is a property of the kind of payment. A bare `force` flag that any caller can set was rejected: any adapter, or any bug in one, could then overdraw with any type.
6. **Where each thing is configured:**

   | | Product version | Account | Transaction type |
   | --- | --- | --- | --- |
   | Arranged overdraft | allowed, maximum limit, rate, fees | the limit, within the product's bounds | no |
   | Technical overdraft | what follows: rate, fee, notice, days to collections | no | may it be forced |
   | Accepted types | the categories its accounts take | later perhaps a block per type | its category |

   Which service may book which types stays deployment configuration (the allow-list by certificate): it is a security boundary, not banking configuration, and tenant staff must not widen it.
7. **Technical overdraft is not a property of an account.** Whether an account can go below its limit follows from the types its product admits, whether those may force, and the account's state at that moment. A savings product that admits no card or direct-debit category cannot be overdrawn in practice. A product that wants no debit balance at all could book the shortfall to an internal loss or receivable account instead: a product term like the fee options, not a switch that lets accounts overdraw.
8. **Products admit categories, not codes.** Every type has exactly one category from a short closed enum (for example `transfer_in`, `transfer_out`, `direct_debit_in`, `card`, `cash`, `bank`), required when the type is defined. A product version lists a handful of categories; a new rail's types fall into existing categories and every product's answer already covers them.
9. **An answer follows its original.** A return, refund or chargeback has the category of the payment it answers, so a product that admits a payment takes its answers and a return is never refused by oversight. The `bank` category (fees, interest, adjustments) is not gated: the product's own blocks and maker-checker govern it.
10. **Default deny.** A category a product version does not name is refused (`type_code_not_for_product`). Forgetting under default allow is silent (a savings account overdrawn by a card); under default deny it is a refusal on the first payment, returned or in suspense, and visible in the rejection rate by reason (ch. 10). A forced debit the scheme settles anyway goes to suspense, as for a closed account.
11. **The checker sees the effect.** Approving a new type shows its category, whether it may force, and the products that will accept it from its effective date; approving a product version shows the categories it admits and the types gained and lost against the previous version.

Core books a forced debit only when all hold: the caller asks to force, the caller may book the type, the type may be forced, and the account's product version accepts the type's category.

## What it means for CBS

**Today.**

- The Ledger has the mechanism: `Overdraw` in `api/proto/cbs/ledger/v1/ledger.proto`, `OVERDRAW_FORCE` skipping only the funds check (D54). Only the fee path uses it (`core/internal/api/fees.go`).
- Core's `PostTransactionRequest` has no way to ask for force: a rail can only be refused with `insufficient_funds` (G216).
- The simulated rail has no inbound debit; `SIMRAIL_DEBIT` serves holds and captures of payments out (G217).
- Posting rules are `posting_rule_legs` (C53), written only by the bootstrap (`core/app/bootstrap.go`); reserved codes are constants in `core/internal/postingrules`; who may book is the flag `-service-type-codes` checked in `core/internal/authz`. Hook policy per type (`SetHookPolicy`) is the only type property that is tenant data behind a command.
- `SetOverdraftLimit` sets the limit per account; no product bounds it, and every active account takes every type code its caller may book (G218).
- The book already places the forcing decision with the rail (ch. 9, "A debit that arrives for an account with insufficient funds is the rail adapter's decision") and type codes in reference data (ch. 4, layer 1).

**To change, once agreed.**

- Book ch. 4: transaction types as reference data with category and forceability; product versions admit categories with default deny; the overdraft block's bounds. Ch. 9: forcing is allowed by the type, never by the caller alone.
- `decisions.md`: why force is per type and not a free flag; why categories and default deny.
- Roadmap: a chunk that can come before step 6, defining types (`DefineTransactionType`, `ListTransactionTypes`, maker-checker) with category and forceability, Core's `PostTransaction` taking the force request under the four conditions, and inbound direct debits on the simulated rail with a traffic case. The product's admitted categories and overdraft bounds go to step 6 with product definitions.

## Open

- The exact list of categories; whether cash and card refunds need categories of their own.
- Whether a product may book a technical shortfall to a receivable or a loss account instead of the customer's main balance, and who approves such a term. Under a seizure the receivable is required: disc. 2.
- A block per type or category on one account (a card stopped, transfers still allowed).
- Q11 in `roadmap.md`: a capture on an account with `block_debits`, such as a card settlement after a block.

## Since
