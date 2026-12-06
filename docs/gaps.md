# Known gaps

What is missing, untested or undecided. Delete an entry when it is closed; never renumber. A gap that a step of `roadmap.md` closes names it there.

## Ledger

- G4 Ids are not monotonic within one millisecond, so rows of one instant have no order.
- G9 A Ledger without TLS (loopback only) trusts the tenant header.
- G197 Commands under a key that is fixed by what they are for (bootstrap, internal-account job, day close, the scheduler's fee and closure commands, the rail's steps) are stamped when made, so a repeat after window plus margin is a new command: a bootstrap that stopped half way and is repeated days later fails on what it already created, and a rail step retried for longer than that could book twice.
- G198 `commands` and `command_log` themselves are never dropped or archived; only the keys are.
- G195 Core has no command that creates or captures an incoming hold: the first user is the custody adapter (step 8).
- G187 No snapshot per day (step 4.1), and no value-dated balance, so `balance.value_dated_changed` has no source (step 5; ch. 2, ch. 5).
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
- G209 Nothing asks for a signature: the signing rule of ch. 9 is kept and kept satisfiable (C183), but no command names an acting party, none waits for a second signer, and a signer's verification is never looked at. It needs a channel that sends commands on a party's behalf (F2).
- G211 A product gives a default rule and no bounds: any well-formed rule is accepted for any account (product definitions, step 6). The console's opening form takes a rule without amounts only, because it does not know the product's asset; amounts are set on the account's page. `signing_rule_clauses` keeps no actor: who changed a rule is in the approval and the event.
- G210 A product's owner kinds are set by the bootstrap and copied; no command changes them, and a new version cannot (products have one version until step 6). An account keeps its product when the rule would no longer admit its owner.
- G66 `SetPartyStatus` racing an opening has no test. A pending account with a second, verified owner stays pending until that party is verified again.
- G69 A constraint change that fails for good holds back every later one of its account until resolved (C81).
- G73 An opening resolved as failed leaves the account `opening` for good; nothing lists or removes it.
- G74 A replay arriving while staff resolve its intent can reach the Ledger; the truth then wins over a written `failed`. Untested.
- G75 After a Ledger outage over about five minutes every pending intent is stuck and needs a click each; no "resolve all".
- G92 No command changes a product's terms.
- G205 The onboarding system is a certificate on Core's service listener: nothing limits which products, entities or parties it opens for (a company's account skips the checker too), and Core keeps no reference to its decision beyond the actor. No channel at the edge reaches `OpenAccount`.
- G145 A failed opening keeps its IBAN reserved; a failed `AddAsset` keeps the code `adding`.
- G219 No seizures or protected allowance (step 6). The book's reserve formula (ch. 2) would let a forced debit beyond the allowance release the creditor's money; disc. 2 proposes that a debit never lowers the reserve and that the shortfall goes to a receivable.
- G218 Transaction types have no category or forceability, and products admit every type: any active account takes any type code its caller may book. `SetOverdraftLimit` has no bound from the product (disc. 1).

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

- G189 A third-party plugin has no way to report its own facts: the idempotent command at the edge that writes the Gateway's outbox is not built (ch. 4); it needs the edge's idempotency (G139). `statement.issued` and the other adapter facts of ch. 5 have no adapter yet.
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
- G119 `hold.released` after a capture does not name the transaction; `reason` and `external_ref` are unclassified on both topics.
- G120 Topics have the broker's 7-day retention and no archive; the partition count (12) must never change and nothing enforces it.
- G121 Redpanda v26.3.1 exited with 133 on arm64; v25.3.1 is pinned. amd64 untried.
- G122 An `account_not_found` rejection is published under an account id that exists nowhere.
- G196 A change of the credit limit alone publishes nothing: the next posting or hold event of the account carries the new limit. `limit.changed` is Core's and not built.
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
- G131 The key that wraps the endpoints' signing keys is a file, read by the webhook sender, the edge and `admin add-endpoint`, and the Ledger's root key is a file too: no key management service or HSM (ch. 6). An endpoint's key cannot be rotated, and the sender keeps an unwrapped key for as long as it runs.
- G132 `gateway admin` has no audit record and takes any tenant id.
- G133 Untested in the webhooks: a hard kill, two instances, broker or Postgres away, a public https endpoint, the binary's commands, and four mutations each behind another check.
- G138 No rate limit or admission control at the edge; no bound on endpoints per tenant; lists are not paged.
- G139 The edge has no audit record and no idempotency key.
- G142 Untested at the edge: expired and foreign tokens, revocation mid-request, the binary's commands, edge with webhooks on one database, gRPC and binary Protobuf.

## Docs for integrators

- G212 No try-it console: it would call Core and the edge from the browser, which needs CORS on both.
- G213 Scalar's search finds operations and models, not the text of the guides.
- G215 Only the operations in `operationSamples` show Go code, and those samples are steps of a guide that lean on its helpers (`commandMeta`, `maker`); the other operations have Scalar's curl only. The token URL of the machine credential in `api/openapi.base.yaml` is `make run`'s Dex: a deployment would serve its own provider's.
- G214 One version of the site, the code's: no version switcher. Updating Scalar is by hand (download, check the integrity, replace the file).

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
- G153 `MAIN`'s name is its code and its functional currency `EUR`; no command changes an entity (4.2).
- G154 Untested in the entity registry: racing approvals for one code, a delisted asset when the job runs, the job as a River job.
- G199 Entity access: a replay of a stored command is answered before the entity check, to anyone of the tenant with the role, the key and the same payload. A refused attempt is not recorded anywhere. An unknown account id is told apart from one of another entity (`account_not_found` against `permission_denied`). No command grants entities: only `core admin set-staff-role`, as the owner.
- G200 Untested per entity: the filters of `ListSuspenseItems`, `ListHookDecisions` and `ListStuckIntents` with rows of two entities, the approval of a suspense return, the console's filter with two entities.

## Suspense, simulated rail, hooks

- G159 A suspense item whose clearing or opening intent failed stays `clearing` or `opening`.
- G160 `SuspenseControl` runs in tests only (step 4).
- G161 The suspense list shows personal data without read audit; a redaction would not reach `suspense_items` and `simrail_payments`.
- G162 A maker may post any unreserved type code, the rail's among them.
- G163 Nothing tells the scheme of a rejected or returned payment: `payment.returned` is published, but the simulated rail sends the scheme no message.
- G165 The rail drops to a log line: a message that waited 1800 times, a capture Core refused after the scheme accepted, a refused `ReleaseHold`. A redelivered payment with other content is a silent duplicate.
- G166 A return refused for another reason than a closed account lands in suspense as `closed_account`.
- G167 A cached identifier that moved books on the account it left for up to 5 minutes.
- G168 One `gateway simrail` per Gateway database.
- G169 Untested on the rail: a lost answer after the first step, two steps at once, cache TTL, a dropped message, `asset_mismatch` and `entity_mismatch`, `reject` of a captured payment, bad flags.
- G170 One hook per type code; the host asks its hooks in a fixed order (`hookhost.First`). No provider registry or conformance kit.
- G206 The fraud scorer (`gateway/internal/fraud`) knows a posting once its event is read, and an uncaptured hold never: payments out in quick succession are each scored without the others. Its rules count postings, not time, and are constants for every tenant. No verdict between allow and veto, so no review queue, and nothing feeds a confirmed fraud back.
- G207 `fraud_postings` is never pruned and keeps the internal accounts' postings. The counterparty is an unkeyed SHA-256 of the name, which a list of names reverses; a redaction does not reach it.
- G208 No test sees a veto of the fraud scorer through Core: `make smoke` has every payment out scored, but its six days have no mule, and at two seconds a day the mule's credits may be read after its payment out is asked about. Untested: two asks under one key at once, a consumer stopped between its rows and its offset.
- G172 Hooks have no metric.
- G173 The hook request with personal fields is kept in `intents.hook_request`, where a redaction would not reach it.
- G174 Two policy approvals for one type code at once: the second fails with an internal error. Untested: concurrent completions asking the hook, a crash between veto and command log.
- G216 Core's `PostTransaction` cannot ask the Ledger for `OVERDRAW_FORCE`: a rail cannot post a debit the scheme obliges the bank to pay, only be refused with `insufficient_funds` (disc. 1).
- G217 The simulated rail has no inbound debit (direct debit, forced card clearing), so the rail's choice between returning and forcing is untested (disc. 1).
- G175 `SetHookPolicy` accepts a type code without a posting rule. A hooked command completed by recovery is asked then, however late.

## Compose stack and dev

- G176 The stack has no console, edge, simulated rail or hook host, and nothing is reachable from the host (C157). Step 4 needs the console there. Separate hosts need TLS on Core's staff listener and the edge, an issuer reachable under one name, and dev certificates for service names (`WriteDevCA` names `localhost` only).
- G177 The synthetic check exports its metric only with an OTLP endpoint and has no alert rule; a failed round leaves the deposit on the account; tested on real services only by `make smoke` and `make stack-check`.
- G178 The stack's services share one environment block with owner DSNs; images not pinned by digest or scanned; certificates end after 90 days; a stopped stack's relay slots retain WAL.
- G201 The traffic (`devstack/traffic`) pays on the simulated rail only: no cash, cards, holds of its own, accounts opened or closed during a run, or staff work. It runs in wall time and books on the business date, so a simulated month is not a month of the bank until the tenant has a clock (step 5). A persona does not see the bank's answer: a refused customer goes on as before. Nothing detects the mule's pattern; only the sanctioned name is vetoed, and only once staff set a hook policy for the rail's type codes. The `shop`, the one company, pays its first wages from an empty account and is refused.
- G203 `make smoke` failed once in three runs on an error of River's leader election in Core, five seconds after its start: `leadership.attemptElect timed out after 5s: error beginning transaction`. Not reproduced, cause unknown; the run before it had been stopped seconds earlier. The smoke run counts errors by the chunk a service writes, so a log line cut in two by the pipe is missed. It sets no hook policy, so the hook host runs and decides nothing.
- G204 A `make run` or `make smoke` that stops leaves its tenant's webhook jobs in the Gateway's queue. The next run has a new wrapping key and retries them: `signing: unwrap: cipher: message authentication failed`, logged as a retry, until `make down`.
- G179 `make run` serves the edge, but Dex's machine clients are fixed and a subject is bound to one tenant for good, while each run has a new tenant: `channel-a` keeps the tenant of the first run on a database until `make down` (`Stack.Edge` says so). So the sandbox registers its endpoint and replays through `gateway admin`. A Dex client per run needs Dex's gRPC API. `console-dev`'s wiring of the sandbox is checked by hand only; its handlers have a unit test.
