# Known gaps

What is missing, untested or undecided. Delete an entry when it is closed; never renumber. A gap that a step of `roadmap.md` closes names it there.

## Ledger

- G4 Ids are not monotonic within one millisecond, so rows of one instant have no order.
- G9 A Ledger without TLS (loopback only) trusts the tenant header.
- G184 No idempotency window (ch. 10): no command of the Ledger or Core carries its issue time, and rows of `commands` and `command_log` are never dropped.
- G185 An account has no normal side (ch. 2): `checked` floors available on a debit only, so a credit can take a debit-normal account above zero.
- G186 No hold kind `incoming` and no pending-credit balance (ch. 2).
- G187 No value-dated balance or snapshot per day; `balance.value_dated_changed` has no source (ch. 2, ch. 5).
- G11 A balance beyond 38 digits is a database error, not a rejection.
- G14 Holds of a suspended tenant do not expire until it is active again.
- G22 `VerifyChain` reads a whole account in one request.
- G27 Two `ledger serve` on one database both cut roots and run the monitor; nothing elects one.
- G31 The monitor's window is a fixed hour; transactions in a longer gap between passes are never checked by `Balanced`.
- G34 The Ledger's `OpenAccount` has no rejection, so a delisted asset makes a stuck intent (G73, G146).
- G192 No redaction command and no `transaction.metadata_redacted` (ch. 6): only `ledger_redaction`'s `DELETE` exists, without maker-checker or an order reference.

## Identity and transport

- G49 Certificates are read at start only; a dev certificate lasts a day, so a `make run` left up loses the Ledger.
- G52 A refused caller leaves no log line or counter.
- G57 No token revocation; Core's listener has no TLS (D35); removing a subject from `staff_roles` needs SQL.
- G58 Refused calls are not in `read_audit` or `command_log`.
- G136 A token is not made out to the Gateway: any token of the issuer for a subject with a credential is accepted. Needs an audience from the identity provider or mTLS.
- G137 A credential lives in Dex (static config, memory storage) and in the Gateway. Issuing one needs a Dex restart; revoking at the Gateway leaves the Dex client; no secret rotation.
- G140 The edge is plain and loopback only, as Core's listener: "public" is the contract, not yet the listener.

## Core commands and lifecycle

- G191 Core serves no personal metadata field (ch. 7): it has no need-to-know role for staff and no party on whose behalf a service asks, so `ListTransactions` returns the non-personal fields only.
- G193 Core has no `ListHolds`, and queries take no minimum sequence (ch. 7).
- G62 Staff cannot see or release a hold, so one blocking a closure waits for its rail. Simulated-rail holds never expire.
- G63 Of the book's controls on manual adjustments only maker-checker is built (no thresholds, finance role, party-role exclusion, daily review, forced overdraw).
- G64 Block, unblock, limit and closure carry no reason. `party_roles` keeps no history beyond approvals.
- G65 Approvals never expire, cannot be withdrawn, and are not paged.
- G66 `SetPartyStatus` racing an opening has no test. A pending account with a second, verified owner stays pending until that party is verified again.
- G69 A constraint change that fails for good holds back every later one of its account until resolved (C81).
- G73 An opening resolved as failed leaves the account `opening` for good; nothing lists or removes it.
- G74 A replay arriving while staff resolve its intent can reach the Ledger; the truth then wins over a written `failed`. Untested.
- G75 After a Ledger outage over about five minutes every pending intent is stuck and needs a click each; no "resolve all".
- G92 No command changes a product's terms.
- G145 A failed opening keeps its IBAN reserved; a failed `AddAsset` keeps the code `adding`.

## Scheduler and fees

- G72 No event or metric for a failed job or a stuck intent; someone looks at `/operations`.
- G76 A `close_day` whose next date changed between attempts sends the fixed key with another payload and stays failed; repair is SQL.
- G80 No command for a calendar's weekdays, cut-off or zone.
- G83 The day close leaves no `command_log` row (D49).
- G85 `Dispatch` stops at the first failure (tests and simulator path only), and reads every tenant without a limit.
- G87 A fee the Ledger refuses on an active account leaves the row open and the job failed; nothing asks again until next month's row.
- G88 A Ledger that never answers balance queries fails no fee job and shows in no queue.
- G89 `partial` waives the rest for good, even if a deposit arrives a minute later.
- G93 No fee reversal or goodwill refund besides a manual adjustment.
- G96 `fees.Due` scans every account of a product with a fee on every dispatch.

## Events and relay

- G188 `ledger_events` publishes whole rows of `balances`, a mutable table, with updates; the book's publication is declared columns (ch. 5).
- G189 The Gateway has no outbox: adapter and plugin facts (`payment.received`, `statement.issued`) have no publication path (ch. 4).
- G99 A day without an outbox partition fails every command with an event; nothing alerts before the 90 days run out.
- G101 A stuck opening emits `command.intent_stuck` for an account that never had `account.opened`. A resolved intent has no event.
- G102 `occurred_at` is when Core recorded the outcome, possibly days after the Ledger executed.
- G105 Event order across aggregates is undefined.
- G107 The relay roles' `REPLICATION` lets them decode every table in any database they can connect to. Before production: `REVOKE CONNECT` from `PUBLIC`.
- G108 How a breaking change of an event is published is undecided (`type` per payload vs `schema_version` on the envelope).
- G109 Whether Dex's `sub` in `actor` is personal data was not checked.
- G110 A `complete` still under way when staff resolve the intent as failed can record its outcome afterwards. Untested: events by `core:scheduler` under `overdraw` and `waive`, events of outcomes recorded by recovery, replay or `ResolveIntent`.
- G111 What was committed before the relay's first start is never published; no backfill.
- G112 A dropped or failed-over slot is recreated silently, losing the gap; an idle slot retains WAL without bound. Before production: slot failover, a limit, an alert.
- G113 Relay throughput was not measured; one transaction at a time, up to four broker round trips each.
- G114 A transaction the relay cannot publish (a message over the broker's limit) stops its whole source.
- G115 The restricted topic is a name only: no ACL, no broker auth. Redaction does not reach the topics.
- G117 Each relay holds two replication connections and slots of `make up`'s 10. A killed test leaves slots that retain WAL (`dev.md`).
- G118 No alert on relay lag; a relay that is behind after a start reports nothing.
- G190 One Ed25519 signer for every webhook endpoint; the book has a key per endpoint (ch. 6).
- G119 `hold.released` after a capture does not name the transaction; `reason` and `external_ref` are unclassified on both topics; two hold events in one transaction carry the same balance.
- G120 Topics have the broker's 7-day retention and no archive; the partition count (12) must never change and nothing enforces it.
- G121 Redpanda v26.3.1 exited with 133 on arm64; v25.3.1 is pinned. amd64 untried.
- G122 An `account_not_found` rejection is published under an account id that exists nowhere.
- G123 Untested in the relay: a keepalive between begin and commit; `DropPartitions` without its lock; Postgres or broker restart; two relays on one slot; an oversized transaction; an unchanged out-of-line column; hold vs transaction order on the topic; a tenant on its own database.

## Webhooks and edge

- G194 No card adapter, no `card.authorised` and no transaction feed (ch. 8).
- G124 The delivery signature was written from memory of Standard Webhooks and not checked against it.
- G125 Waiting or parked restricted events keep personal fields in `cbs_gateway` without a time limit.
- G126 Delivered rows are never deleted; the table is not partitioned.
- G127 A message that is no event, or names another tenant, is skipped and only logged.
- G128 A topic new to the group is read from the start; a new endpoint gets nothing from before it was added.
- G129 One slow endpoint can hold all 20 workers; no limit per endpoint or tenant, no circuit breaker.
- G130 A job River discards after 25 failures leaves its stream waiting, not parked.
- G131 One signing key for all tenants, from a file; no rotation path. The book wants an HSM.
- G132 `gateway admin` has no audit record and takes any tenant id.
- G133 Untested in the webhooks: a hard kill, two instances, broker or Postgres away, a public https endpoint, the binary's commands, and four mutations each behind another check.
- G138 No rate limit or admission control at the edge; no bound on endpoints per tenant; lists are not paged.
- G139 The edge has no audit record and no idempotency key.
- G142 Untested at the edge: expired and foreign tokens, revocation mid-request, the binary's commands, edge with webhooks on one database, gRPC and binary Protobuf.

## Identifiers, assets, entities

- G146 Two `SetAssetStatus` at once may apply in different orders at the Ledger and in Core.
- G147 One number range per entity, no command to change it. Every dev tenant's `MAIN` has bank code `99999`. National formats and partner-issued numbers are not modelled.
- G148 Identifiers are stored in clear in `identifiers`, their history, `approvals.request`, `command_log.response` and the outbox.
- G150 `AddAsset` and `SetAssetStatus` take effect at once by a maker alone, with no `config.change_approved`.
- G180 The pro rata fee rounds half even, fixed in `currentaccount.Fee`; no block parameter before step 6. `platform/money` has no function that rounds.
- G181 The edge serves no asset list: a tenant learns the scale from `asset.added` only.
- G182 The console asks Core for the account and the assets before each command with an amount, and per amount on the approvals page: no cache. Untested there: an asset of scale 0 or 8 end to end.
- G183 `AddAsset` takes any scale for any code: `EUR` with scale 3 is accepted (C162). No ISO 4217 table.
- G151 `ResolveIdentifier` takes the value as stored: spaces or small letters are `not_found`.
- G152 Untested: commands racing for one identifier, move events on a webhook, two asset commands at once. Retiring the last identifier of an open account is allowed.
- G153 `MAIN`'s name is its code and its functional currency `EUR`; no command changes an entity (M3).
- G154 Untested in the entity registry: racing approvals for one code, a delisted asset when the job runs, the job as a River job.
- G156 Staff see every entity (M2); account events name the entity only in `account.opened` and postings (M3).

## Suspense, simulated rail, hooks

- G159 A suspense item whose clearing or opening intent failed stays `clearing` or `opening`.
- G160 `SuspenseControl` runs in tests only (step 4).
- G161 The suspense list shows personal data without read audit; a redaction would not reach `suspense_items` and `simrail_payments`.
- G162 A maker may post any unreserved type code, the rail's among them.
- G163 `payment.received` and `payment.returned` are not built; nothing tells the scheme of a rejected or returned payment.
- G165 The rail drops to a log line: a message that waited 1800 times, a capture Core refused after the scheme accepted, a refused `ReleaseHold`. A redelivered payment with other content is a silent duplicate.
- G166 A return refused for another reason than a closed account lands in suspense as `closed_account`.
- G167 A cached identifier that moved books on the account it left for up to 5 minutes.
- G168 One `gateway simrail` per Gateway database.
- G169 Untested on the rail: a lost answer after the first step, two steps at once, cache TTL, a dropped message, `asset_mismatch` and `entity_mismatch`, `reject` of a captured payment, bad flags.
- G170 One hook per type code and one in the host; no provider registry or conformance kit.
- G171 A vetoed payment in is `rejected` at the rail, not held in suspense, and not retried: `hook_policies` has no veto action and `suspense_items.reason` no screening value (ch. 4). No freeze from a debit block with a sweep hold (ch. 2).
- G172 Hooks have no metric.
- G173 The hook request with personal fields is kept in `intents.hook_request`, where a redaction would not reach it.
- G174 Two policy approvals for one type code at once: the second fails with an internal error. Untested: concurrent completions asking the hook, a crash between veto and command log.
- G175 `SetHookPolicy` accepts a type code without a posting rule. A hooked command completed by recovery is asked then, however late.

## Compose stack and dev

- G176 The stack has no console, edge, simulated rail or hook host, and nothing is reachable from the host (C157). Step 4 needs the console there. Separate hosts need TLS on Core's staff listener and the edge, an issuer reachable under one name, and dev certificates for service names (`WriteDevCA` names `localhost` only).
- G177 The synthetic check exports its metric only with an OTLP endpoint and has no alert rule; a failed round leaves the deposit on the account; tested on real services only by the demo and `make stack-check`.
- G178 The stack's services share one environment block with owner DSNs; images not pinned by digest or scanned; certificates end after 90 days; a stopped stack's relay slots retain WAL.
- G179 The sandbox registers its endpoint and replays through `gateway admin`, not the edge: Dex's machine clients are fixed and a subject is bound to one tenant for good, while each `make run` has a new tenant. A Dex client per run needs Dex's gRPC API. `console-dev`'s wiring of the sandbox is checked by hand only; its handlers have a unit test.
