# Audit, compliance and security {#ch-trust}

## Audit and compliance

The core's job is to make every balance provable and every action attributable. Compliance decisions are made by plugins; the evidence for them is stored in the core.

**Audit guarantees built into the core.**

1. **Append-only money records.** Postings, transactions and hold events are never updated or deleted. The database role the service runs as has no update or delete rights on those tables. Two tables beside them are not append-only, and neither is the record. The table of open holds is a working copy derived from the hold events and can be rebuilt from them. Transaction metadata sits in a table of its own, where the only change allowed is a redaction.
2. **Tamper evidence.** Postings are hash-chained per account, over a hash of each posting's metadata so that a personal field stays redactable. A periodic root hash is signed and written to write-once storage outside the core's control.
3. **Command log.** Every command is recorded with actor, authentication context, on-behalf-of, time, payload hash, outcome and correlation id. Rejected commands are recorded too.
4. **Configuration history.** Every version of every product, rule and reference item is kept with proposer, approver and effective dates.
5. **Reproducibility.** A system-generated posting (interest, fee, tax) stores the product version and inputs used. An auditor can recompute it and get the same amount.
6. **Bitemporal queries.** Booking time and value date together answer "what was the balance on date X, as we knew it on date Y".
7. **Segregation of duties.** Maker-checker on manual postings, configuration, limit overrides and block removal. Role and attribute based authorisation on every command. Break-glass access is time-limited and logged.
8. **Read audit.** Staff access to account data is logged, not only writes.

Together these answer the standard audit question for any posting: who or what caused it, under which rule version, approved by whom, and has it been altered since.

**What the hash chain covers.** Each posting's hash covers the previous posting's hash on the same account, its tenant, account, sequence number, entity, asset, direction, amount, its three times, and a hash of the transaction header. The header hash covers the transaction id, idempotency key, type code, the reversed transaction or captured hold, actor, correlation and causation ids, and a metadata hash. The metadata hash covers one salted hash per field, so a redacted field leaves the chain intact and a short value cannot be guessed from its hash. Derived values such as the balance after the posting and telemetry context are not hashed. The encoding is a canonical form with a version: fields are length-prefixed and each kind of hash starts with its own tag, so no two inputs share an encoding. A stored row records the version it was hashed with, and a change to the form is a new version that the verifier reads alongside the old.

**Compliance: what the core provides and what plugins do.**

| Requirement | Core provides | Plugin does |
| --- | --- | --- |
| Sanctions and fraud screening | Pre-commit hook; decision stored on the transaction | Screens, manages cases |
| Transaction monitoring (AML) | Complete event stream | Detects patterns, files reports |
| Freezes and legal orders | Block types on accounts: debit block, credit block, full freeze, earmarked amount with reason and authority reference | Receives and tracks the orders |
| KYC gating | Account cannot activate until an external party-status flag is set | Verifies identity, sets the flag |
| Data protection | No customer-master data; payment data typed, classified, masked and redactable; region pinning per tenant | Customer master handles access and erasure requests |
| Record retention | Retention class per record type; legal hold flag that suspends deletion | Archive storage |
| Client money safeguarding | Account flags and daily reconciliation against safeguarding accounts | Reports to the regulator |
| Crypto travel rule | Stores the reference to originator and beneficiary data on the transaction | Custody or rail adapter exchanges the data |
| Loan loss accounting | Arrears days, schedule and cash-flow events | Staging and expected-loss calculation |
| Tax reporting | Withholding calculation and postings | Builds and files the reports |

: Compliance duties, core and plugin {#tbl-compliance .stack}

**Retention versus erasure.** Financial records must be kept for years by law, and personal data must be erasable. Keeping customer-master data out of the core resolves most of that conflict: the ledger keeps a party id forever, and the customer master deletes what that id points to.

**Payment data stays in the ledger.** Counterparty name, account identifier and reference text are part of the payment and are kept as long as the posting. They are financial record data, so retention rules govern them. A separate store would need the same retention, access control and audit trail, plus a join on every transaction list.

Controls that follow from holding it:

1. Metadata fields are typed and classified. The system knows which fields are personal data; there is no free-form blob.
2. Personal fields are masked in logs and in staff views without a need-to-know role. They are not encrypted at field level: every reader of the record needs them in clear (statements, the transaction feed, AML monitoring, disputes), so a field key would only move the access decision to whoever holds it. Grants, row-level security, encryption at rest and the read audit protect them, as they protect the balances.
3. The hash chain covers a hash of each posting's metadata, not the metadata itself. A field can then be redacted under legal order without breaking the chain. Redaction is a command with maker-checker and an order reference. It erases the field's value and its salt and keeps the field's hash, and it is the only write the service role has on the metadata table. It emits `transaction.metadata_redacted`, so every copy outside the core, the transaction feed included, erases the field too.
4. Events carry these fields only on the tenant's restricted topic, which named consumers may read. The warehouse receives them under its own access controls.

Erasure during the retention period: the duty to keep transaction records for anti-money-laundering and accounting law most likely overrides an erasure request for these fields, from a customer or a counterparty alike. After the period, the retention job deletes them with the record. Both need a data protection opinion per jurisdiction.

The exact list of duties depends on jurisdiction and licence type, open decision D4.

## Security and trust boundaries

Every caller is one of four kinds of principal, and each kind gets its own credential type, scope and network path. The ledger takes commands only from Core. The one other thing that reaches it is the relay, which reads its publication and can write nothing.

**Principals.**

| Principal | Authenticates with | Authorised by | Reaches |
| --- | --- | --- | --- |
| Service (Ledger, Core, Gateway) | Mutual TLS with short-lived workload certificates | Fixed allow-list of caller and operation | Core to Ledger; Gateway to Core; Core to the Gateway's hook and port host; the relay to the publications of Ledger and Core. Nothing else |
| Channel or bank system | OAuth client credentials or mutual TLS, per tenant | Scopes per command and query, plus party role on the account | Command and query API at the gateway edge |
| Staff | The institution's identity provider, with multi-factor sign-in | Roles and attributes, maker-checker on sensitive commands | Back-office console only; no direct API or database |
| Plugin | One credential per plugin, per tenant, per environment | The contracts it is registered for, and nothing wider | Its contract endpoints through the gateway |

: Principals {#tbl-principals}

**Rules.**

- An account opened by the bank's onboarding system needs no checker. Its decision (identity check, sanctions and PEP screening, fraud score, a credit check if the product lends) follows rules that are versioned and changed under maker-checker, keeps its inputs and the rule version, and is sampled for review afterwards; a referred application is decided by people there. An account staff open needs a checker. Either way the account is pending until its owner is verified.
- The end customer never authenticates to the core. The channel does that and passes the party id as on-behalf-of. Core checks the party's role on the account and logs both identities.
- A plugin credential is scoped to contract, tenant and transaction types. A statement plugin cannot post. A rail adapter can post only its own transaction type codes and only to its own settlement accounts.
- Hook and port calls from Core to a plugin are signed and carry a tenant. Plugin responses are validated against the contract schema; a malformed veto counts as a timeout and follows the fail policy.
- Plugins run outside the core's network zone. Third-party plugins get no route to Ledger, Core's database or the broker's internal topics.
- No human has standing write access to a production database. Break-glass is a time-limited role with a ticket reference, a second approver and a session recording, and emits `access.break_glass_used`.
- Secrets live in a secrets manager and are injected at start. None are in configuration, product definitions or events.

**Keys and encryption.**

- Encryption in transit everywhere, including inside the cluster. Encryption at rest for databases, backups, the broker and the event archive, with keys per tenant where the isolation model allows it.
- Keys are held in a key management service backed by a hardware security module. The core never sees raw key material.
- Two signing uses need the HSM: the periodic root hash of the posting chain and the daily control snapshot. Webhooks are signed per delivery, too often for the HSM, so each endpoint has a signing key of its own that the key management service wraps.
- Crypto asset keys are not the core's problem by design. They stay with the custody provider. The core holds only the credential to instruct the custodian, and withdrawal instructions above a threshold need a second approval at the custodian as well.
- Key rotation is routine and tested. Signed artefacts carry a key id so old signatures stay verifiable.

**Threats the design must answer.**

| Threat | Control |
| --- | --- |
| Insider posts money to their own account | Maker-checker on manual postings, staff cannot act on accounts where they hold a party role, daily review of adjustment postings |
| Insider opens accounts for customers who did not ask | Customers open accounts through the onboarding system, which has their consent; an account staff open needs a checker |
| Compromised plugin credential | Narrow scope, per-tenant credential, rate limit, anomaly alert on posting volume per credential, one-step revocation |
| Compromised Core issues bad postings | Ledger invariants still hold; internal accounts carry posting-type allow-lists; reconciliation against nostro and custody detects the outflow |
| Database administrator alters history | Append-only grants, hash chain, signed roots stored outside the core's control |
| Replay or duplicate submission | Idempotency keys, signed requests with expiry |
| Cross-tenant read or write | Tenant taken from the credential, never from the payload; enforced again at the data layer (D2) |
| Malicious product configuration | Schema validation, bounds, maker-checker, simulation before activation |

: Threats and controls {#tbl-threats .stack}

A formal threat model and an external penetration test are go-live gates, not later work. Card data is out of scope: card numbers stay with the card processor and never enter the core.
