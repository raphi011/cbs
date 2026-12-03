# Build status

What is built, what is next, and what differs from `implementation-plan.md`. The plan is the specification; this file is the state. Whoever finishes a chunk updates this file in the same change: tick the chunk, add its deviations, rewrite "Next".

To pick up the work: read `implementation-plan.md` sections 1 to 3 and the current step, then this file. Run `make up && make test` before changing anything.

## Step 1. Ledger

- [x] **Chunk 1. Scaffolding, platform, schema.** `go.mod` with pinned tools, `Makefile`, `compose.yaml`, buf and sqlc config. `platform/{clock,id,money,tenant,testdb}`. `ledger/db`: migrations 00001 to 00003 (all step 1 tables, forced RLS, grants, `ledger_events` publication), `Migrate`, `EnsurePartitions`. `ledger maintain`. Tests: schema rules, exact grant list per role, P3 (grants half), P8, partitions, publication. Reviewed by a second agent with mutation checks.
- [x] **Chunk 2. API and posting.** `api/proto/cbs/ledger/v1` and `api/gen`. sqlc queries. `ledger/internal/api`: Connect handlers, request validation, request hash, idempotency through `commands`, registry commands (`CreateCalendar`, `CreateAsset`, `SetAssetStatus`, `CreateEntity`, `DefineMetadataField`, `OpenAccount`), queries (`GetBalances`, `ListPostings`, `GetTransaction`, `GetCommand`). `ledger/internal/posting`: `PostTransaction` without holds, sweep and personal metadata. `ledger/internal/chain`: canonical form version 1 with frozen test vectors. `ledger/internal/model` and `monitor.Balanced`. Tests: rapid state machine (P1 for these commands, P2 and a recomputation of every hash after each step), P4 without reversal, K clients racing for one balance (part of P5), rejections, tenant boundary, month boundary. Eight mutations of the service code were each caught by a test. Not reviewed by a second agent.
- [x] **Chunk 3. Holds, reversal, constraints.** Proto and handlers for `SetAccountConstraints`, `CloseAccount`, `ReverseTransaction`, `CreateHold`, `AdjustHold`, `CaptureHold`, `ReleaseHold`, `ListHolds`. `ledger/internal/accounts` (balance lock, available, funds rule, constraints, close). `ledger/internal/holds` (create, adjust, release, the event and row writer, expiry worker `ExpireDue` and `RunExpiry`). `ledger/internal/posting`: capture and sweep inside `Post`, `Reverse`. `model/` and the rapid state machine cover every command (P1, P2, hash recomputation, hold event streams). Plain tests: hold lifecycle, blocked account, expiry over two tenants, constraints and close, reversal with P4 (20 concurrent reversals book one), P5 (8 clients against a reader; limit cut and block racing a debit), P7 (sweep, sweep race, overdrawn swept account, net change of 0), C22 (capture and hold of 0 on an overdrawn account). 21 mutations of the service code were run: all caught. The P4 race holds the balance lock until the racers queue, because on a cold pool they never overlapped. Not reviewed by a second agent.
- [x] **Chunk 4. Day close, chain verification, monitor.** Proto and handlers for `CloseDay` and `VerifyChain`. `ledger/internal/dayclose`. `ledger/internal/chain`: `VerifyAccount`, roots (`CutRoot`, `CutRoots`, `Root.Verify`, `VerifyRestore`), `Signer` with `KeySigner`, `RootSink` with `DirSink`. `platform/fieldcrypt` (AES-256-GCM, `KeyProvider`, `Static`); personal metadata fields go to `transaction_pii`. `monitor/`: `Balanced` over a window, `Accounts` (chain, balance, holds), `Partitions`, `Run`. The state machine has `close day`, personal fields, and P3's first-read check after every step. Plain tests: `TestCloseDay`, P11 (`TestCloseDayRacesPostings`, `TestCloseDayWaitsForPosting`), P6 (`TestVerifyChain`: 18 kinds of damage, each detected and repaired), P10 (`TestRedaction`), `TestRoots`, `TestMonitor`. 24 mutations of the service code were run: all caught. P11 found that the plan's calendar row lock starves `CloseDay` (D13). Not reviewed by a second agent.
- [ ] **Chunk 5. Binary and publication.** `ledger serve`, `ledger admin create-tenant`, `app/`. P9 through `pglogrepl`. B1. `make demo-ledger`. `platform/telemetry`. CI workflow, depguard rules.

Chunks 2 to 5 are a proposed split, not confirmed by the user.

Steps 2 to 10: not started.

## Next

Chunk 5: `ledger serve` (the handler, `holds.RunExpiry`, and loops around `chain.CutRoots` and `monitor.Run`, which are single passes), `ledger admin create-tenant`, `ledger/app`, P9 through `pglogrepl`, B1 (include the shared calendar lock, now an advisory lock), `make demo-ledger`, `platform/telemetry` (the monitor's metrics), CI workflow, depguard rules. `serve` needs a `KeyProvider`, a `Signer` and a `RootSink` from configuration; the dev forms are `fieldcrypt.Static`, `chain.LoadKeySigner` and `chain.DirSink`.

Still open before the first migration is merged: the user's review of the canonical hash form (Q2, R1), now with the root hash and the stored form of a personal field (C34, C35). And the user's review of D13, which replaces a locking rule of the plan.

## Deviations from the plan

- D1 Roles are created by the superuser in `compose/initdb/01-ledger.sql`, not in goose. Roles are cluster objects, the owner must exist before it migrates, and it cannot grant `REPLICATION`. Grants are in migration 00002.
- D2 `ledger maintain` runs the migrations and then creates partitions. The plan names no migrate command.
- D3 goose is used as a library only; no goose CLI is pinned. No Down migrations.
- D4 `ledger_redaction` has column `SELECT` on `(tenant_id, transaction_id, field)` of `transaction_pii`, which `DELETE ... WHERE` needs. It cannot read `ciphertext`.

- D5 Steps 1 and 7 of the posting transaction (advisory lock, lookup and insert in `commands`) are in `ledger/internal/api` (`service.run`), not in `posting`. They are the same for every command, and the stored response and the request hash are API forms. `posting.Post` is steps 2 to 5 and runs in the same database transaction.
- D6 No `assets/` package. The registry commands, `OpenAccount` included, are one insert each and live in the handlers. `accounts/` exists since chunk 3 (D10).
- D7 `platform/id` gained `NewAt(time.Time)`. `transactions` gained `hash_version` and a CHECK (S1, S2 below). The plan's table of columns does not list either.

- D8 `open_holds` gained `last_event_seq`, which the plan's column list lacks. `event_seq` of the next event is read from it under the balance lock, as `seq` is from `balances.last_seq`, instead of a scan of `hold_events` over all partitions.
- D9 `CaptureHold` is `posting.Post` with `Input.Capture`, not a function of `holds/`. A capture is a posting transaction, and `posting` already imports `holds` for the sweep, so `holds` cannot import `posting`. `holds` exports the two steps every hold change is made of: `Shift` (in memory) and `Record` (event and `open_holds` row).
- D10 `accounts/` holds what the commands on an account share (`Lock`, `Available`, the funds rule `Short`, the rejection reasons of more than one package) besides `SetConstraints` and `Close`.
- D11 The locking rule says `accounts` and `open_holds` are read only after the balance lock. Two reads come before it, both of values that never change: a hold command finds its calendar through `accounts.asset_id` in the statement that locks the calendar (the request names no asset), and the expiry worker lists the accounts that have expired holds. Everything else is read after the lock; the worker claims its rows after it.
- D12 `platform/tenant.Router` gained `Pools()`, for jobs that span tenants.

- D13 The calendar lock is an advisory lock, not a row lock: shared (`pg_advisory_xact_lock_shared`) for posting and hold commands, exclusive for `CloseDay`, keyed by tenant and calendar. The plan says `FOR SHARE` and `FOR UPDATE` on the calendar row. PostgreSQL grants `FOR SHARE` past a waiting `FOR UPDATE`, so postings that overlap starve the close: in the first run of P11 the first `CloseDay` waited 336 ms, until all 120 postings were done. Advisory locks queue in order. The business date is read in a statement after the lock, because the locking statement's snapshot is older than a close it waited for. `CloseDay` holds one calendar lock and takes nothing after it, so the order of the shared locks cannot deadlock.
- D14 Verification and roots are in `chain/` as the plan's layout says, so `chain` now imports `store`. `chain.go` stays free of the database. `posting.StoredField` is an alias of `chain.StoredField`.
- D15 `store.EachTenant` (hand-written, in the sqlc output package) is the loop over active tenants for the root job and the monitor. `holds.ExpireDue` keeps its own loop.
- D16 `chain.CutRoots` and `monitor.Run` are single passes without a ticker loop; `ledger serve` (chunk 5) schedules them. No `VerifyChain` over a tenant: the query takes one account, the monitor takes a sample.
- D17 `api.NewHandler` and `posting.Post` take a `fieldcrypt.KeyProvider`. With nil, a personal field is refused with `unimplemented` as before, and `VerifyChain` leaves personal values unchecked.

## Decisions the plan left open

Made during the build, not confirmed by the user.

- C1 CHECK value sets: `tenants.status` (active, suspended), `assets.rounding` (half_even, half_up, down, up), `assets.status` (active, delisted), `metadata_fields.type` (string, integer, decimal, boolean, date, timestamp), `metadata_fields.classification` (personal, non_personal), `accounts.status` (open, closed). `assets.class` is from the book.
- C2 Column types: `idempotency_key`, `actor`, `correlation_id`, `causation_id`, `traceparent` are text; `response` is bytea; `metadata` and `metadata_field_hashes` are jsonb; `rank` is integer; `type_code_allowlist` is text[] with NULL meaning all.
- C3 Foreign keys only between registry tables. None from the partitioned append-only tables.
- C4 Indexes beyond the primary keys: `postings(tenant_id, transaction_id)`, `transactions(tenant_id, reverses_transaction_id)` partial, `open_holds(tenant_id, account_id)`, `open_holds(tenant_id, expires_at)` partial. `entities.code` is unique per tenant.
- C5 `money.Amount` is a signed count of minor units without the asset. `Parse` accepts only the canonical integer form (API and hash form); `ParseDecimal` and `Format` take the scale.
- C6 sqlc maps `uuid` to `id.ID` and `numeric` to `money.Amount`.

- C7 Every command is idempotent through `commands`, the registry commands included. Ids of new objects are generated by the Ledger and returned.
- C8 `CommandMeta` (idempotency key, actor, correlation id, causation id) is a field of every command; `traceparent` is the HTTP header. The request hash covers the command type and the payload, not the meta. A replay with another correlation id returns the stored response.
- C9 Same key with another payload or another command: Connect code `already_exists`.
- C10 (widened by C20 in chunk 3) Only `PostTransaction` has business rejections. A rejection is a normal response with `rejection_reason` set, stored and replayed like any other. Reasons, checked in this order, each over all postings: `account_not_found`, `account_closed`, `entity_mismatch`, `asset_mismatch`, `unbalanced`, `debits_blocked`, `credits_blocked`, `type_code_not_allowed`, `insufficient_funds`. Everything else (malformed request, undefined metadata field, failed registry command) is a Connect error and leaves no `commands` row, so the key can be used again.
- C11 (replaced by C22 in chunk 3) Funds check: per checked account, only if the transaction lowers its balance; then `available` after all postings must be at least the highest `min_available` of its debit postings (0 if none). A net credit to an overdrawn account is accepted.
- C12 `value_date` and `min_available` are per posting. `value_date` defaults to the business date.
- C13 Calendars are locked through the asset ids the request names, before the balance locks; the asset check then proves they are the accounts' assets. `accounts` is read only under the balance lock.
- C14 Metadata: the API takes `map<string,string>` with values already in the form of the field's type (integer and decimal without leading zeros, `true`/`false`, `YYYY-MM-DD`, RFC 3339 in UTC); the value is hashed as given. A string must not contain U+0000. `transactions.metadata` stores `{field: {value, salt}}` for non-personal fields, because the plan names no place for their salt. `metadata_field_hashes` is `{field: hex}`. A personal field is refused with `unimplemented` until field encryption exists (chunk 4).
- C15 A metadata field cannot be redefined. A delisted asset refuses `OpenAccount`; postings on its accounts are not affected (the book's delisting procedure is a product process).
- C16 Commands need an active tenant in `tenants` (`permission_denied` otherwise). Queries rely on row-level security only.
- C17 `commands.response` is the serialised Protobuf response message. `GetCommand` returns it as bytes.
- C18 Limits: idempotency key 1 to 255 bytes, 1000 postings per transaction, 1000 accounts per `GetBalances`, page size 100 by default and 1000 at most.
- C19 (replaced by C36 in chunk 4) `monitor.Balanced` scans the whole tenant.

- C20 Rejections: every refusal that depends on the state of an account, hold or transaction is a stored rejection (`rejection_reason` in the response, `outcome = rejected`), for all seven commands of chunk 3. This widens C10. New reasons: `hold_not_found` (not an open hold of the named account), `capture_exceeds_hold`, `transaction_not_found`, `already_reversed`, `balance_not_zero`, `holds_open`. A malformed request stays a Connect error.
- C21 `SetAccountConstraints` replaces all constraints at once: both block flags, the allow-list (absent: all type codes; present and empty: none), the credit limit (empty: 0) and the sweep hold. Core has to restate what it wants to keep.
- C22 Funds rule, replacing C11: a checked account rejects a change only if it lowers `available` and leaves it below the floor (0, or the highest floor given). C11 said "lowers its balance"; the two differ once holds exist. Consequences: a capture is accepted on an overdrawn account (it takes what the hold reserved), a hold of amount 0 and a lowered hold are always accepted, and the sweep raise needs no exemption of its own.
- C23 Sweep flag: `accounts.sweep_hold_id` is set with `SetAccountConstraints` and must be an open hold of that account, of any kind. A transaction's net credit to the account (credits minus debits in that transaction, if positive) raises the hold: one `adjusted` event with the `transaction_id`. The flag is cleared in the transaction that ends the hold (release, expiry, capture with release).
- C24 A hold may have amount 0, at creation and after an adjust or capture. It stays open (the book's seizure hold waits for credits at 0) and it blocks `CloseAccount` with `holds_open`.
- C25 `AdjustHold` sets the new amount, not a difference, and changes nothing else. There is no command to change `expires_at`, `rank`, `reason` or `external_ref`.
- C26 `AdjustHold`, `CaptureHold` and `ReleaseHold` name `account_id` and `hold_id`, so the balance can be locked before `open_holds` is read.
- C27 `CaptureHold`: `amount` must equal the sum of the debit postings on the held account (`invalid_argument` otherwise). `remainder` is an enum that must be set: `RELEASE` ends the hold (`captured`, then `released` if something was left), `KEEP` leaves it open, also at 0. `transactions.hold_id` and the header hash carry the hold. Rejections in order: those of a posting up to the allow-list, `hold_not_found`, `capture_exceeds_hold`, `insufficient_funds`.
- C28 `ReverseTransaction`: the reversal has the original's type code, no metadata, the original's value dates and the current business date; its postings follow the original's by account id and seq. It is subject to closed accounts, block flags and the allow-list. `overdraw` must be set: `REJECT` runs the funds check, `FORCE` skips it. A rejected reversal leaves the original reversible. A reversal can itself be reversed. Reversing a capture does not restore the hold; a credit of a reversal is swept like any other.
- C29 Expiry: a hold expires when `expires_at <= now` of the injected clock, in the worker's next pass; until then it counts and can be captured. `expires_at` need not be in the future and is truncated to microseconds. Only active tenants; one transaction per account; the event's actor is `ledger:hold-expiry`; no `commands` row. `RunExpiry` waits on a wall-clock ticker between passes.
- C30 `SetAccountConstraints` and `CloseAccount` take no calendar lock; the plan names it for posting and hold commands only.
- C31 `ListHolds` returns the open holds of one account, without pages. `GetTransaction` returns `reverses_transaction_id` and `hold_id`; `GetCommand` returns `hold_id`, which is set on an accepted hold command.

- C32 `CloseDay`: `calendar_not_found` and `business_date_not_current` are stored rejections (C20). A next date that is not later than the date being closed is `invalid_argument`. The response carries the new current date. The Ledger does not know holidays: the next date is whatever Core sends.
- C33 `VerifyChain` takes one account and checks its whole chain from seq 1 in pages of 1000, in one transaction: seq without a gap, `balance_after` as the running sum, each posting hash over the recomputed header, each stored metadata value against its field hash, metadata and header hash against the transaction row, the head (`last_seq`, `last_hash`) and `booked`. A chain that does not verify is a normal response with `valid = false` and a text; an unknown account is `not_found`. The head is read first, so postings booked during the check are beyond it.
- C34 A personal field is stored as `nonce || AES-256-GCM(salt || value)`. The GCM associated data is tenant id, transaction id and field name, so a ciphertext does not open in another row. `KeyProvider` has `Current` (key id and key for new values) and `Key` (by id, for stored ones); keys are not per tenant. `GetTransaction` does not return personal fields; nothing in the API does.
- C35 Root: the manifest is every account of the tenant (an account without postings has seq 0 and the zero hash), read in one statement. `root_hash` is SHA-256 over hash version, tenant id, `cut_at` in microseconds, the number of accounts, then account id, `last_seq` and `last_hash` of each, length-prefixed as in the chain. The signature is Ed25519 over the root hash; `key_id` is the first 8 bytes of the SHA-256 of the public key, in hex. The row and the sink write are in one transaction: a sink failure rolls the row back. `DirSink` writes `<dir>/<tenant id>/<root id>.json`, once. `VerifyRestore` checks signature, root hash, and each account's hash at the manifest's seq.
- C36 Monitor: `Balanced` checks transactions booked inside a window (`booked_at >= since`) and all balances; `Accounts` checks the given accounts; `Run` takes a random sample per tenant (`ORDER BY random()`, marked `shortcut:`) and checks that partitions exist for the current month and the next two. A broken invariant is an error that wraps `ErrViolation`. No metrics yet (`platform/telemetry` is chunk 5).

## Schema questions

Settled in chunk 2, in migration 00001:

- S1 `transactions.hash_version smallint NOT NULL` records the canonical form of `metadata_hash` and `header_hash`.
- S2 The month is derived from the UUIDv7. `posting.Post` builds the id from `booked_at` (`id.NewAt`), and `transactions` has `CHECK (uuid_extract_timestamp(transaction_id) = date_trunc('milliseconds', booked_at))`. A lookup by id adds `booked_at >= t AND booked_at < t + 1 ms` with `t = id.Time()`. No reference needs a `booked_at` column. Checked with `EXPLAIN ANALYZE`: 12 of 13 partitions removed, for `transactions` and `postings`.

Open:

- S3 No foreign key from `postings` to `transactions`. Can be added later.
- S4 A role with `REPLICATION` can decode the whole database with another output plugin; grants do not bound `ledger_relay`. Affects the plan's claim that the relay "cannot read anything else".
- S5 Creating a partition takes `ACCESS EXCLUSIVE` on the parent for an instant. Relevant to `maintain` under load (step 10).
- S6 `id.Parse` accepts upper-case hex. Harmless so far: hashes take the 16 bytes of an id, never its text.

## Plan proposals implemented without review

- R1 Hash chain canonical form version 1 (Q2), in `ledger/internal/chain/chain.go`. As the plan states it, with these details added: a field is a 4-byte big-endian length and the bytes; ids are their 16 bytes; `seq` and the hash version are 8-byte big-endian integers; `booked_at` is microseconds since the epoch as an 8-byte integer; dates are `YYYY-MM-DD`; an absent optional field (reverses, hold, correlation id) has length 0. `field_hash` is `SHA-256(salt || value)` without length prefixes, the salt being 16 bytes. Things a reviewer may want changed: `balance_after`, `causation_id` and `traceparent` are not hashed; the header hash has no version field of its own (the posting hash starts with the version and covers the header hash); no domain separation between the four kinds of hash. `TestGolden` freezes the output.
- R2 `READ COMMITTED` with row locks: advisory lock per idempotency key, calendars `FOR SHARE` by calendar id, balances `FOR UPDATE` by account id. The race tests pass; removing the `FOR UPDATE` or the advisory lock makes them fail.

- R2, changed in chunk 4: the calendar lock is an advisory lock (D13).
- R2, extended in chunk 3: an advisory transaction lock per original for reversals, taken after the one for the idempotency key and before the calendars. Removing it, or the lookup behind it, fails `TestReversal`.
- R3 Hold rules, as the plan states them: `authorisation` counts in `pending_debit`, the other kinds in `reserved`; only an `authorisation` may carry `expires_at`; `block_debits` rejects new holds, raises and captures (a capture on a blocked account is rejected with `debits_blocked`; Q11 stays open); `ReleaseHold` is always allowed; `CloseAccount` needs zero in `booked`, `pending_debit` and `reserved` and no open hold.

## Known gaps

- G2 With no tenant set, a read of an empty table returns no rows instead of an error, because the policy is evaluated per row. Inserts always fail.
- G3 `make test-prop` runs `-run '^TestProp'`: the rapid state machine only. P4, P5 and P7 are plain tests and run with `make test`.
- G4 Ids are not monotonic within one millisecond.
- G5 Old template databases (`tmpl_*`) accumulate until `make down`.
- G6 Concurrent `ledger maintain` runs are untested.
- G9 Nothing serves the handler outside tests (`ledger serve` is chunk 5). No authentication beyond the trusted header.
- G10 An error that is not mapped returns Connect code `internal` with the database error text. Acceptable while Core is the only caller; review at step 2.
- G11 A balance beyond 38 digits fails the transaction with a database error instead of a rejection.
- G12 `GetBalances` and the response of `PostTransaction` carry no asset or entity; the caller knows them.
- G13 A rapid failure writes a reproduction file under `ledger/internal/api/testdata/rapid/`. Not ignored by git.

- G14 The holds of a suspended tenant do not expire until it is active again.
- G15 Nothing starts `holds.RunExpiry` (`ledger serve` is chunk 5). Two workers at once, and a `Router` with a dedicated database, are untested.
- G16 The state machine logs how often each command was accepted and each rejection reason was reached (`go test -v -run TestProp`), but asserts none of it. In a run of 100 every reason was reached; the rarest were `ReverseTransaction insufficient_funds` (1 to 5), `CloseAccount holds_open` (3 to 7) and sweep raises (4 to 14). About 45% of postings, 20% of captures and 55% of new holds were accepted.
- G17 `TestConstraintRacesDebit` delays the constraint by 0 to 0.7 ms so that both orders happen (about half each on the development machine). On a much slower or faster machine one order may dominate; the test logs the split.
- G18 `rank` is stored and returned, nothing orders by it. `hold_events` has no query in the API.
- G19 Nothing schedules `chain.CutRoots` or `monitor.Run` (`ledger serve` is chunk 5).
- G20 Personal fields can be written and redacted but not read: no query returns them, and the relay that decrypts them is step 3.
- G21 No re-encryption after a key rotation; old key ids must stay in the `KeyProvider`.
- G22 `VerifyChain` reads a whole account in one request. An account with millions of postings needs a range or a job.
- G23 The first-read check of P3 runs in the state machine only, and `chain_roots` has no rows there.
- G24 The calendar lock of the hold commands has no test of its own: holds carry no business date, so nothing observable depends on it.
- G25 Calendar lock keys are a 64-bit hash of tenant and calendar. A collision makes two calendars share a lock, which costs waiting and nothing else.

## Tool facts

- Checked: `sqlc` under `go tool` builds and generates with `CGO_ENABLED=0`.
- Checked: logical decoding ignores row-level security. `ledger_relay` decoded an insert on `ledger_events` while its `SELECT` on the table failed for lack of a tenant. The initial table copy is a `SELECT` and would hit the policy.
- Checked: an inactive logical replication slot does not block `DROP DATABASE`. An active one was not tested.
- Open: whether `COPY FROM` works on a table with row-level security. Not tried; postings are inserted one statement each.
- Checked: pgx encodes `[]id.ID` as `uuid[]` and scans a `NULL` `text[]` to a nil slice and `'{}'` to an empty one, which the allow-list relies on.
- Checked: `uuid_extract_timestamp` (PostgreSQL 17 and later) is accepted in a CHECK on a partitioned table.
- Checked: jsonb and text reject U+0000. Found by the state machine.
- Checked: rapid's `IntRange` favours the bounds, so `IntRange(1, n) == 1` is far more frequent than 1 in n. The generator weights with `SampledFrom` over repeated values.
- Checked: rapid's `Repeat` draws the action names with equal weight; an action listed under several names is drawn that much more often. The average run is 30 actions; `flag.Set("rapid.steps", ...)` in `TestMain` changes the default and a flag on the command line still wins. The Ledger's API tests set 50.
- Checked: `FOR UPDATE SKIP LOCKED` on `open_holds` and a second `pg_advisory_xact_lock` in one transaction work as `ledger_app` under row-level security.
- Checked: sqlc generates `:exec` for a `SELECT ... FOR SHARE` that is run for its lock only.
- Changed: `pgregory.net/rapid` went from v1.2.0 (indirect) to v1.3.0 when it became a direct dependency.
- Checked: a row's `FOR SHARE` is granted while a `FOR UPDATE` on it waits; advisory locks queue in order (D13).
- Checked: `to_regclass` works as `ledger_app`, and `sqlc.embed` on a join of two partitioned tables.
- Open: River's migration SQL export, and whether its scheduling follows the injected clock.

## Local setup

- Postgres 18 from `make up` on `localhost:54329`, superuser `postgres` / `postgres`. Role passwords equal the role names. Dev only.
- `CBS_TEST_ADMIN_DSN` points the tests at another server.
- `newEnv(t)` in `ledger/internal/api/harness_test.go` serves the handler on a test server over such a database; `seed` gives a tenant with a calendar, an entity and an asset. The fixture has `constrain`, `limit`, `hold`, `wantBalance`, `wantEvents` and `wantPostings`; `holds_test.go` adds `capture`, `adjust` and `release`; `integrity_test.go` adds `closeDay`, `defineField`, `history` (postings in two months with metadata, a capture and a reversal) and `asOwner` (damage and repair a row). `newEnv` serves with `testKeys`; `newEnvWith(t, nil)` is a service without field encryption.
- `ledgertest.New(t)` gives a migrated database per test with pools for the owner, app and redaction roles and a test clock at 2026-01-15. Partitions exist from January 2026 to January 2027.
