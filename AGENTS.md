# CBS

A core banking system in Go and PostgreSQL: a multi-asset double-entry ledger, account and product lifecycle on top of it, and everything else plugged in through contracts.

## What this project is

A learning project: its purpose is to learn how a real core banking system is built. Two rules follow.

- **Build it as the real thing.** Design and code to the standard of a production CBS: the invariants, the audit trail, tenant isolation, idempotency, failure handling and the tests that prove them. When the proper solution and a shortcut differ, build the proper one. A shortcut that stays gets a `shortcut:` comment with its limit.
- **Nothing is deployed, so nothing is frozen.** There is no production, no customer data and no external consumer. Change any API, event, schema, stored form or hash form in place, and refactor freely when a better design shows. Write the code for the current design only: one shape per contract, no compatibility branches, no backfills for older data, no deprecation steps. `make down && make up` gives every database a fresh start.

The second rule is about this repository's own history. The system's design still covers what a real bank needs at runtime (expand, migrate, contract; event versions; legacy migration), because that is part of what is being learned.

## Where things are written down

- `book/manuscript/01-overview.md` to `12-decisions.md`: the current design, cited as (ch. N). It is not fixed: when a better design shows, ask the user before changing it and say why it is better. Once they agree, change the book in the same change as the code, so the two never disagree.
The book holds no build order or step numbers: everything about building it is under `docs/`.

- `docs/roadmap.md`: the ten steps, their chunks, what each is done when, and "Now" at the top. Read "Now" and the current step before starting work.
- `docs/decisions.md`: why the code is as it is where it does not say, and the rules for the repository and the databases (tools `T`, entities `E`, legal questions `L`, build decisions `C` and `D`, schema `S`, hash form and locks `R`). The book's own decisions are cited as "book D2".
- `docs/gaps.md`: what is missing or untested (`G`), by area.
- `docs/dev.md`: local setup, the benchmark, tool behaviour checked by hand.
- `docs/discussions/`: domain questions talked through with the user, one file each in a fixed structure (its `README.md`), cited as (disc. N). A conclusion reaches the book and the other documents only once the user agrees.
- `docs/banking-terms.md`: the words of the domain (balances, holds, the sweep, contract and balances, value dates, payments undone, loan components, seizures), each with what it means, why it matters and where the code has it.
- `docs/technical-concepts.md`: the engineering ideas a system that holds money is built on (exact amounts, idempotency, dual writes, the hash chain and others), each with its problem, its rule and where the code does it.

Both are living documents: when work brings up a term or concept they lack, add it in the same change.

Search the reference files by id or keyword when you touch an area. Finishing a chunk includes, in the same change: tick it in `roadmap.md` and rewrite "Now"; cut the next step into chunks when it becomes current; add the chunk's gaps and those decisions whose reason the code does not show (what the code does is not a decision to list); teach `devstack/traffic` what the chunk lets a customer do (the Traffic rule below). Delete an entry that stops being true instead of marking it closed, and never renumber: code comments cite the ids.

Reading any of these documents for work includes trimming the part you read: delete what is stale, repeated or already said by the code, and shorten what stays. Text that nobody checks against the code goes stale, so keep there only what is still true and still needed.

## Layout

One Go module, three services, each with a database of its own and no access to another's, except that the relay reads the publications of the Ledger and Core.

- `ledger/`: postings, holds, balances, the hash chain, the business date. Takes internal ids only; knows nothing of products, parties or identifiers. Core is its only caller.
- `core/`: accounts, products, parties, approvals, identifiers, entities, fees, pre-commit hook policies, the scheduler, the outbox. One module per group of tables under `core/internal/`, each with its own sqlc `store` that only that module imports. `core/internal/api` runs every command: intent, pre-commit hook if the type has one, Ledger call, outcome.
- `gateway/`: the relay (write-ahead log to the broker), webhooks, the public edge with the docs for integrators under `/docs/`, the simulated rail, the hook host. It calls Core at Core's listener for services; Core calls its hook host.
- `console/`: back-office UI (templ, htmx). A client of Core's API with no database.
- `platform/`: shared code without business logic. `api/proto`: the contracts; `api/gen` is generated and committed.
- `e2e/`: tests over real services. `devstack/`: starts the services as processes for `make run` and `make smoke`; `devstack/cmd/stack-init` sets up the Compose stack. `devstack/sandbox` is the page of `make run` that plays the world outside the bank; `devstack/traffic` plays its customers: personas, the actions of a day from a seed, a runner that sends them.

Import rules are enforced by the compiler (`internal/`) and by `depguard` in `.golangci.yml`; a new module or `store` package needs its rule there.

## Commands

`make up` starts Postgres, Dex, Redpanda and two viewers in Docker; `make test`, `make smoke` and `make run` need it. Then:

- `make gen` regenerates from SQL, `.proto` and `.templ` files; `make fix` applies what tools repair by themselves (`go fix`, `golangci-lint --fix`, the formatters, `go mod tidy`). CI fails when either leaves a diff.
- A Stop hook (`.claude/hooks/stop.sh`) runs `make gen fix lint` when a Claude turn ends with code changed, and hands back what it could not repair. Do not run the three by hand before stopping; do not hand-fix what `make fix` fixes.
- `make lint`, `make test`, `make test-prop`, `make smoke`, `make stack-check`: all pass before a chunk is done. CI runs the same, with `buf breaking` and `govulncheck`.
- `make stack`: the services as containers (Compose profile `stack`, images from `Dockerfile`) with the synthetic-tenant check every minute; `make stack-check` waits for a round that passed. A new binary or a variable a service needs goes into `Dockerfile` and `compose.yaml` too.
- `make run`: the whole stack with a new tenant and the console; it prints where to sign in. `make smoke` is the same stack under six simulated days of `devstack/traffic`, then checked: every payment ended where the scheme's last word puts it, a synthetic round, the Ledger's invariants, no error in a log. Both use the same ports, so one at a time.

Tools are pinned in `go.mod` and run as `go tool <name>`. Install nothing besides Go and Docker.

## Rules of the code

- **Tenant.** Every table starts with `tenant_id` and has forced row-level security; every transaction goes through `platform/tenant`, which sets the tenant. The tenant comes from the caller's credential, never from the payload. The tables that are exceptions are listed in `docs/decisions.md` (D74).
- **Entity.** Staff work for some legal entities or for all. The database does not separate entities: a new command or query of Core checks the caller's entities, and a new list filters by them (C175, `core/internal/api/access.go`).
- **Append-only.** History tables take `INSERT` and `SELECT` only, by grant. A correction is a new row: a reversal, a new event, a new version.
- **Idempotency.** Every command of the Ledger and Core carries a key. The same key with the same payload returns the stored response; with another payload it is an error. The Gateway's edge has none yet (G139).
- **Money.** An amount in a contract or a posting is a positive integer in the asset's smallest unit, with a direction; `money.Amount` holds it. Floats never hold money.
- **Time and ids.** Read time from the injected `clock.Clock`, and make ids with `platform/id`.
- **Locks.** A fixed order, written down in `docs/decisions.md` (R2, C146). A new lock states its place in that order.
- **SQL.** Hand-written, in `db/queries`, generated by sqlc. Migrations are goose SQL files in `db/migrations`, forward only.
- **Traffic.** A change that adds something a customer or a counterparty can do (a rail, a card, a product, a command they trigger), or changes how an existing one behaves, adds it to `devstack/traffic` in the same change: its `Kind`, its case in the `Runner`, the moves of the personas who would do it, and the persona's test. A new kind of customer is a new persona. Staff work and internal jobs are not traffic.
- **Docs.** A change that adds or changes something an integrator can call, receive or implement (an operation of `cbs.core.v1`, `cbs.gateway.v1` or `cbs.ports.v1`, an event, a header, a rule of their use) updates its proto comments and its guide in `gateway/internal/devdocs/guides` in the same change. The reference is generated from the comments; Go code in a guide is a region of an `e2e` test (`// sample: name` to `// sample end`), never typed into the Markdown.
- **Core changes the Ledger through an intent**, so a crash between the two converges by recovery under the same key. The day close (D49) and the bootstrap (D82) call the Ledger under fixed keys instead.

## Tests

- Tests run against the real Postgres, broker and Dex, as the service's app role; the superuser only creates the test databases. A test database per test comes from `ledgertest`, `coretest` or `gatewaytest`.
- A test that moves money asserts the full posting set. The `e2e` harness ends every test with the Ledger's invariant check.
- New behaviour gets a test that fails without it. Check that by breaking the code once (a mutation) and watching the test go red.
- Money arithmetic has golden files (`-update` rewrites them; the diff is the review).
