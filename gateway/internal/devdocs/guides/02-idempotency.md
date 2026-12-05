# Idempotency and errors

Every command of Core is executed once per idempotency key, so a command whose answer did not arrive can be sent again without booking twice.

## The key

`CommandMeta.idempotency_key` is 1 to 255 bytes and new for each command: a UUID, or an id of your own system such as the payment's. `issued_at` is when the command was first sent.

A retry sends the same request: the same key, the same `issued_at`, the same payload. Core answers it with the response it stored the first time and executes nothing.

- The same key with another payload, or for another command, is `already_exists`: the caller has a bug.
- A command issued longer ago than the idempotency window, or in the future, is `out_of_range`. Retry within minutes, not days.

## Retry on no answer

Retry when no answer came: `unavailable` (Core or the network is away) and `deadline_exceeded`. Back off between attempts.

<!-- sample: retry -->

A command whose Ledger call keeps failing ends in Core's stuck-intent queue, which staff resolve. Until then, sending it again answers `unavailable`. Resolved as failed, it answers `aborted`: nothing was executed, and it can be sent as a new command with a new key.

## A refusal is an answer, an error is not

Core tells two kinds of "no" apart:

- **Refused**: the request was valid and the state of the account said no. The response has `rejection_reason` set, such as `insufficient_funds` or `account_not_active`. It is stored like any other outcome: the same request again gets the same refusal. Send a new command with a new key once the state has changed.
- **Error**: the request was not executed. `invalid_argument` for a malformed request (an amount that is not a positive integer, a missing key), `not_found`, `permission_denied`, `unauthenticated`. Fix the request; a retry of it fails the same.

<!-- sample: outcome -->

Each response message in the [API reference](/docs/reference) lists the rejection reasons its command can give.

## Why it works like this

Idempotency across the services, the intent and its recovery are in the book's [chapter 2](https://github.com/raphi011/cbs/blob/main/book/manuscript/02-ledger.md) and [chapter 6](https://github.com/raphi011/cbs/blob/main/book/manuscript/06-trust.md).
