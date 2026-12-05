# Concepts

The technical ideas a system that holds money is built on, each with the problem it solves, the rule, and where this repository does it. The book says what the design is and `decisions.md` why a detail is as it is; this file explains the idea behind both, for a reader who has not built a bank before.

Code is cited by path and name, not by line. Add a concept when a new one comes up in the work, and correct an entry in the change that makes it untrue.

## Money

### Exact amounts

**Problem.** A binary float cannot hold 0.10, so sums drift by fractions of a cent, and two systems that round at different moments stop agreeing. A fixed-size integer overflows for assets with 18 decimal places.

**Rule.** An amount is an integer count of the asset's smallest unit (cents for EUR, wei for ETH). The scale belongs to the asset, not to the amount. A decimal such as "12.34" is a presentation, made at the edge of the system from the scale. Nothing rounds on the way in: a value with more decimal places than the asset has is refused.

**Here.**
- `platform/money`: `Amount` wraps a `big.Int`, is immutable, and has no division. `ParseDecimal("12.34", 2)` is 1234; `ParseDecimal("12.345", 2)` is an error.
- Stored as `numeric(38,0)`; `ScanNumeric` refuses a value with a fractional part.
- In contracts and events an amount is an integer string (C50), so one value has one byte form, which the hashes and the idempotency check need.
- The console converts with the scale Core serves and refuses extra decimal places (C57, C159).

### Rounding belongs to the calculation

**Problem.** Dividing money (interest, pro-rata fees, tax, conversion) leaves a remainder. Where the remainder goes is a business and legal rule, and it differs per calculation, so it cannot be a property of the currency.

**Rule.** The Ledger takes integers and never rounds. Whatever computes an amount states its rounding mode, does the arithmetic on integers, and has golden files, since a changed result is a changed charge to a customer (C160).

**Here.** `core/internal/products/currentaccount`: `Fee` prorates a monthly fee by days with `big.Int` `QuoRem` and rounds half even by hand. Its `testdata` golden file is the review of any change.

### Double entry

**Problem.** If a balance is a number that commands add to and subtract from, money can appear or vanish through a bug and nothing shows it.

**Rule.** Money never changes in one place only. A transaction is a set of postings, each a debit or a credit of one account, and the debits equal the credits per asset and per legal entity. So the balances of a whole book always sum to zero, and any break of that is detectable.

**Here.**
- `ledger/internal/posting`: `validate` nets the postings per (entity, asset) and rejects with `unbalanced`.
- A posting carries a positive amount and a direction (`D` or `C`), never a signed amount: a sign convention is the classic source of inverted bookings.
- `ledger/internal/monitor`: `Balanced` checks the same over stored data, per transaction and per book.
- `TestPropLedgerMatchesModel` (`ledger/internal/api/prop_test.go`) runs random command sequences against an in-memory model.

### Booked, held, available

**Problem.** A card authorisation promises money that is not paid yet. If only booked money counts, the customer can spend it twice before the capture arrives.

**Rule.** An account has more than one balance. `booked` is the sum of postings. A hold reserves an amount without a posting. What may be spent is `available = booked - pending_debit - reserved + credit_limit`, and the funds check is on `available`. A capture turns a hold into a posting in one transaction.

**Here.**
- `ledger/internal/accounts`: `Available` and `Short`. The check rejects only a change that lowers `available` and leaves it below the floor, so a credit to an overdrawn account is never refused (C22).
- `ledger/internal/holds`: `Create`, `Adjust`, `Release`; `Shift` moves the amount in the hold and in the balance component together. Kinds and expiry: R3.
- `TestConcurrentSpend`, `TestConcurrentClientsKeepAvailable`: parallel debits never take `available` below the floor.

### Three times on every posting

**Problem.** "When did this happen" has several answers in a bank: when the system wrote it, which accounting day it belongs to, and from which day it earns interest. A payment arriving at 23:59:59 on a Saturday shows all three apart.

**Rule.**
- `booked_at`: the wall clock at the write. For audit and order only.
- `business_date`: the accounting day, which moves when the day is closed, not at midnight. Reports and the general ledger use it.
- `value_date`: the day the money counts from for interest. May lie before or after the business date.

**Here.**
- `postings` in `ledger/db/migrations/00001_schema.sql` has all three.
- `ledger/internal/dayclose`: `Close` takes the calendar lock exclusively, so no posting commits with a date that is already closed (D13). `TestCloseDayRacesPostings` is the check.
- Core's calendar has a cut-off, a zone and holidays (C91).

## Not losing or doubling money

### Idempotency

**Problem.** A network call has three outcomes: success, failure, and no answer. After no answer the caller must retry, and without protection the retry books the payment twice.

**Rule.** Every command carries a key chosen by the caller. The first execution stores the response under the key, in the same database transaction as the effect. A repeat with the same payload returns the stored response and does nothing. The same key with another payload is an error, since it is a client bug that must not be answered with someone else's result. Two concurrent requests with one key are serialised.

**Here.**
- Ledger: `service.run` in `ledger/internal/api/command.go`: advisory lock on (tenant, key), lookup in `commands`, the command, the `commands` row, all in one transaction.
- Core: `core/internal/commandlog`; the log of commands is also the idempotency store.
- The payload is compared by a hash over a hand-written canonical encoding (`requestHash`, `commandlog.Hash`), because Protobuf bytes are not stable across library versions.
- A rejection is stored and replayed like a success; a malformed request leaves no row, so the key stays usable (C10).
- `TestIdempotency` (Ledger), `TestConcurrentSameKey` (`e2e`).
- Not yet at the Gateway's edge: G139.

### Rejection is not an error

**Problem.** "Insufficient funds" and "the database is down" need opposite reactions: the first is a final business answer, the second must be retried. One error channel for both makes clients retry what will never work, or give up on what would.

**Rule.** A refusal that depends on the state of the business (funds, a blocked account, a closed day) is a normal, stored response with a reason code. An error means the command was not decided, and the same key may be sent again.

**Here.** `rejection_reason` in the Ledger's responses (C10, C20); the reason constants in `ledger/internal/posting` and `ledger/internal/accounts`. Core answers a failed Ledger call with `unavailable` and keeps the intent pending (C48).

### The dual write problem

One change that has to land in two systems (two databases, or a database and a broker) with no transaction spanning both. Whichever is written first, a crash before the second leaves them disagreeing, and neither knows. Retrying blindly doubles the write; not retrying loses it. Two-phase commit solves it in theory and is avoided in practice: brokers and remote services rarely support it, and a coordinator that dies holds locks on every participant.

The working answer is always the same shape: make one write the source of truth, in one local transaction, and derive the other from it by a process that repeats until it succeeds, against a receiver that ignores repeats. The next two entries are the two forms of it here: an intent for a call to another service, an outbox for an event.

### Two services, one outcome

**Problem.** A dual write between two services: Core and the Ledger have separate databases, so no transaction spans both. A crash after the Ledger booked and before Core recorded it leaves Core not knowing whether money moved.

**Rule.** Write down what you are about to do before doing it, do it under a key derived from that record, and let a recovery job finish every record that has no outcome by sending the same call again. Idempotency at the callee turns "at least once" into "exactly once". No distributed transaction is needed.

**Here.**
- `core/internal/intents`: an intent row holds the Ledger request; `LedgerKey` is `core:<intent id>`. `Recover` completes pending intents.
- The path is two transactions with the call between them (C47), orchestrated in `core/internal/api`.
- After 10 failed recoveries an intent is `stuck` and waits for staff. `ResolveIntent` asks the Ledger what happened and never sends the command again, since a payment executed hours late is its own incident (C87, C88).
- `TestCrashBetweenIntentAndOutcome` (`e2e/core_test.go`).

### A decision on history, in milliseconds

**Problem.** A fraud check runs before the payment is booked and must answer within the caller's timeout. Its rules need what the account did before ("three strangers paid in, now nearly all of it leaves"), which lives in another service's database and is too much to read per payment.

**Rule.** Keep the history where the decision is made, built from the event stream ahead of time, so that scoring is one keyed read. The copy lags the truth, so the same question asked twice can score differently: store the first answer under the caller's key and replay it. Record with the answer which rule set gave it and with what score, or nobody can say later why a payment was stopped.

**Here.**
- `gateway/internal/fraud`: `Run` copies postings from the restricted topic, `Hook` reads the newest 200 of the account and stores its decision in `fraud_decisions` before it answers. The reference is `rules-v1:score=70`.
- `TestHookScoresWhatTheEventsTold`: the answer under a key stands after the account moved on.
- What the lag costs: G206.

### Events without a lost or phantom message

**Problem.** A dual write between a database and a broker. Either order can fail halfway: a booked payment nobody hears of, or an event for a payment that was rolled back.

**Rule.** The event is a row written in the transaction of the change (the outbox), and a separate process publishes committed rows. Delivery is then at least once, so every event has an id and consumers deduplicate. Order is kept per aggregate (one account), not globally.

**Here.**
- `core/internal/outbox`: `Append` runs in the caller's transaction and numbers events per aggregate under a lock.
- `gateway/internal/relay` reads the write-ahead log through a replication slot and confirms to Postgres only what the broker confirmed. The slot is its only state.
- `gateway/internal/webhooks`: one stream per endpoint and key, the next event only after the last was confirmed; an event that keeps failing is parked and holds its stream back, so order survives a failure.

### Concurrency: locks in a fixed order

**Problem.** Two withdrawals read the same balance, both see enough, both book. Or two transfers lock the same two accounts in opposite order and deadlock.

**Rule.** Every read of state that a decision depends on happens under a lock, and locks are always taken in the same global order. The isolation level is stated, not inherited. Race tests that run the conflicting commands in parallel are the proof; removing a lock must turn one red.

**Here.**
- Ledger order (R2): idempotency key, original of a reversal, calendars, then balances `FOR UPDATE` by account id. See the comment at the top of `posting.Post`.
- Core order: C146.
- `platform/tenant`: `InTx` sets `READ COMMITTED` itself.
- `TestConcurrentSpend`, `TestSweepRace`, `TestConstraintRacesDebit`, `TestConstraintChangesRace`.

## Trusting the record

### Append-only history

**Problem.** If a booking can be edited or deleted, the books prove nothing: not to an auditor, not in a dispute, not when hunting a bug.

**Rule.** History is only ever added to. A mistake is corrected by a new entry that undoes it, so both the mistake and the correction stay visible. The database enforces it, not the code's good behaviour.

**Here.**
- `ledger/db/migrations/00002_security.sql`: the app role has `SELECT, INSERT` only on `transactions`, `postings`, `commands` and the other history tables.
- `posting.Reverse` books the mirror of a transaction; a transaction is reversed at most once.
- Mutable tables (`balances`, `open_holds`) are caches of the history and are checked against it by `monitor.Accounts`.

### Tamper evidence: the hash chain

**Problem.** Grants stop the application from rewriting history, but not a database administrator or a restored backup that is subtly wrong.

**Rule.** Each posting's hash covers its content and the hash of the account's previous posting, so changing or removing any posting breaks every hash after it. The heads of all chains are hashed into a root that is signed and stored outside the database. A hash needs a canonical form: exactly one byte sequence per value, versioned, and never changed in place.

**Here.**
- `ledger/internal/chain/chain.go` is the specification (R1): length-prefixed fields, a tag per kind of hash so no two kinds share an input, `PostingHash` starting with the version.
- `TestGolden` freezes the form; `TestEveryFieldIsCovered` fails when a stored column is not hashed.
- `chain/verify.go`: `VerifyAccount` recomputes a chain. `chain/roots.go`: `CutRoot` signs a root, `VerifyRestore` checks a restored database against one.

### Personal data in an immutable record

**Problem.** Data protection law requires deleting personal data; an append-only, hashed ledger cannot delete anything without breaking its chain.

**Rule.** The chain covers a salted hash of each personal field, not the value. The value and its salt are stored in a separate table. Deleting that row erases the data and leaves the hash, so the chain still verifies; without the salt nobody can confirm a guessed name against the hash. The value is not encrypted: every reader of the record needs it, so grants, masking and the read audit protect it (book D7).

**Here.**
- `chain.FieldHash`, `transaction_pii`.
- The `ledger_redaction` role may delete from `transaction_pii` and cannot read the value (D4).
- `VerifyChain` accepts a missing value only for a field classified as personal (C153). `TestRedaction`.

### Invariants checked while running

**Problem.** Tests show the code was right on the day it was written. A bank needs to know the data is right today.

**Rule.** State the invariants (books sum to zero, no gap in an account's sequence, balance equals the sum of postings, holds match their events) and run them against production data continuously, with an alert on the first violation.

**Here.** `ledger/internal/monitor`: `Balanced`, `Accounts`, `Run`. `App.CheckInvariants` in `ledger/app` runs at the end of every `e2e` test. `make stack` runs a synthetic deposit and withdrawal every minute (C156).

## Who may do what

### Tenant isolation

**Problem.** One forgotten `WHERE tenant_id = ...` shows one bank's customers to another.

**Rule.** Isolation is enforced below the queries, in the database, so a missing filter returns nothing instead of everything. The tenant comes from the caller's credential, never from a field the caller fills in.

**Here.**
- Row-level security, enabled and forced on every table, by the migrations (`00002_security.sql` in the Ledger and Core).
- `platform/tenant`: `InTx` sets `cbs.tenant_id` for the transaction only (`is_local`), so it cannot leak to the next user of a pooled connection.
- No service role bypasses it; the exceptions are listed in D74.
- `TestTenantBoundary`.

### Separation inside a tenant

**Problem.** A banking group runs two licensed banks as one tenant. Staff of one bank must not see or change the other's accounts, and row-level security by tenant does not help: both banks are the same tenant.

**Rule.** Where the database does not separate, one place in the service does, and every path goes through it: commands, queries, lists and approvals. A refusal keeps nothing. What concerns the whole tenant needs a grant of everything, which is its own fact and not the list of what exists today.

**Here.** `core/internal/api/access.go` (C174 to C177): `run` checks every command after it found its account, lists filter in SQL, an approval carries its entity so the checker needs it too. `TestEntityAccess`, and `TestAuthorisation` runs its matrix again for staff without an entity.

### Who a customer is, and who signs

**Problem.** A company cannot walk into a branch. Somebody acts for it, and the bank is liable if that somebody had no right to. The law also treats a consumer and a company differently: what a product may charge, what must be disclosed, what is guaranteed.

**Rule.** The system that decides a command knows whether a party is a natural or a legal person, and nothing more about it. A product says which kinds may own it. Only natural persons sign, each through a role on the account, and the account's signing rule says who signs alone and who together.

A rule nobody can fulfil locks the money in, so it is refused when it is made, not found when a payment is due: every change of the rule or of the signers is checked against the other.

**Here.** `parties.kind`, fixed by `Put` in `core/db/queries/parties`; `product_versions.owner_kinds`; both checked in `check` (`core/internal/api/lifecycle.go`) (C182). The rule and its signers: `core/internal/api/signing.go` (C183), `TestSigningRule`, `TestSigningAtOpening`. Nothing asks for a signature yet (G209).

### Maker-checker

**Problem.** One person, or one stolen login, should not be able to move money or change a product alone.

**Rule.** A sensitive command is requested by one person and takes effect only when a different person approves it. The rule is in the system, not in a procedure.

Where a system decides a case by rules (straight-through processing, as for most account openings), the second person checks the rules instead of each case: changing them needs maker-checker, each decision keeps its inputs and the rule version, and a sample is reviewed afterwards.

**Here.** `core/internal/approvals`: the maker's command is stored as a pending command and changes nothing (C77). The decider must not be the maker: `own_request` in `core/internal/api/lifecycle.go` and a CHECK in the schema (C79). An opening by the onboarding service runs at once (C179).

### An audit trail on every change

**Problem.** After an incident, "who did this, as part of what, and why" must be answerable from the data.

**Rule.** Every command records the actor, a correlation id shared by everything one request caused, and a causation id naming its direct cause. They travel into the postings' header and the events.

**Here.** `CommandMeta` in the contracts; `commands` and `command_log` hold accepted and rejected commands alike; `chain.Header` hashes actor, correlation and causation; `outbox.Origin` carries them into events.

## Engineering habits that follow

### Injected time and sortable ids

**Problem.** Code that calls `time.Now()` cannot be tested at month end or across a day close, and random ids scatter writes across an index.

**Rule.** Time comes from one injected clock. Ids are UUIDv7: time-ordered, so inserts go to the end of the index and the id itself names the partition.

**Here.** `platform/clock` (`Test` moves only when told to; truncated to microseconds, which is what Postgres stores, so a value read back equals the one written). `platform/id`. `transactions` has a CHECK that the id's time is `booked_at`, so a lookup by id reads one partition (S2).

### Money that cannot be applied

**Problem.** A payment arrives for an account that is closed or does not exist. It cannot be booked to the customer, and it cannot be dropped: the bank has the money.

**Rule.** Book it to a suspense account, an internal account for items awaiting a decision, and track each item until it is applied or returned. A suspense balance that is not zero is a to-do list with an owner.

**Here.** `core/internal/suspense`: an item is opened, then cleared to an account or returned, under maker-checker.
