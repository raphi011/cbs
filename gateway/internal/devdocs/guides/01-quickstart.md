# Quickstart

Open an account, book a deposit on it and read its balance, against the stack of `make run`.

## What `make run` gives you

`make run` starts every service with a new tenant and prints where each is:

- **Core API**: Core's commands and queries (`cbs.core.v1.CoreService`). Its address changes with every run.
- **Docs**: this site, on the Gateway's edge, which also serves the webhook operations.
- Two users of the tenant, `maker@example.com` and `checker@example.com`, password `password`, at the identity provider (Dex) on `http://127.0.0.1:5556/dex`.

The Go code below uses the generated clients:

```
go get connectrpc.com/connect github.com/raphi011/cbs
```

Every operation is also plain JSON over HTTP: each operation in the reference below has a curl call, and those the guides use have their Go code too.

## Get a token

Core takes a bearer token of the identity provider. The token names the user; their tenant and role are Core's data, so no request names a tenant. In `make run` the user signs in with a password, as the client `console` (secret `console-dev-secret`):

<!-- sample: token -->

Without an accepted token a call is `unauthenticated`; with a role that may not call the operation, `permission_denied`.

## Make a client

<!-- sample: client -->

Every command carries a `CommandMeta`. Its idempotency key makes a retry safe: [Idempotency and errors](#description/idempotency-and-errors) says how.

## Open an account

An account belongs to a party, and the party must be verified first. `OpenAccount` needs a checker: it records an approval, and `Approve` by another user opens the account. The maker cannot approve their own request.

<!-- sample: open-account -->

The tenant of `make run` has the products `current_account` (for natural persons) and `business_account` (for legal persons), and the legal entity `MAIN`. `ListEntities` and `GetAccount` show what there is.

## Post a transaction and read the balance

A transaction names its type code, which picks the posting rule: `DEPOSIT` credits the customer's account from the bank's cash clearing account. Amounts are integer strings in the asset's smallest unit, so `"10000"` is 100.00 EUR. A float never holds an amount.

<!-- sample: deposit -->

`booked` is what is on the account; `available` is what can be spent now: holds and pending debits are taken off, an overdraft limit is added. `ListTransactions` gives the entries one by one, with the balance after each.

## Why it works like this

The design is in the book: the ledger and its balances in [chapter 2](https://github.com/raphi011/cbs/blob/main/book/manuscript/02-ledger.md), products and the four-eyes rule in [chapter 4](https://github.com/raphi011/cbs/blob/main/book/manuscript/04-products.md).
