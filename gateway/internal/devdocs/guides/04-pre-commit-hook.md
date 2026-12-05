# Writing a pre-commit hook

A pre-commit hook decides on a payment before it is booked: Core asks it after recording the command and before anything reaches the Ledger, and waits for the answer. Screening against sanctions lists and fraud scoring are hooks.

## The contract

The hook implements `cbs.ports.v1.HookService` and its one operation, `PreCommit` (under **Webhooks** in the reference). Core calls it; the hook calls nobody. The request names the command (`PostTransaction` or `CreateHold`), the type code, the account, the amount and what the rail knows of the payment, such as the counterparty's name. The answer is a verdict:

- `VERDICT_ALLOW`: the command goes on.
- `VERDICT_VETO`: the command ends with `screening_vetoed`; under a policy with `VETO_ACTION_DIVERT` the money is booked to screening suspense instead (`screening_diverted`). `reason` and `reference` (your case id) are stored with the decision, at most 255 bytes each.
- An error, no answer in time or `VERDICT_UNSPECIFIED`: Core applies the type's failure policy.

<!-- sample: hook -->

Core may ask twice about one command, with the same `decision_key`: after a crash, or when two of its processes complete the command at once. Give the same answer and open no second case. Core acts on the first answer it stored.

## Serve it

Core calls the hook over mutual TLS: it presents its certificate, and the hook answers only a caller with a certificate of the bank's CA. The tenant is in the request's `Cbs-Tenant` header.

<!-- sample: hook-serve -->

## Turn it on

Nothing asks the hook until the tenant sets a policy for a type code: `SetHookPolicy` (it needs a checker) with

- the mode: `HOOK_MODE_FAIL_CLOSED` rejects the command with `screening_unavailable` when the hook does not answer, `HOOK_MODE_FAIL_OPEN` lets it on, `HOOK_MODE_OFF` stops asking;
- the timeout: how long Core waits, at most 10 seconds;
- what a veto does: reject (the default) or divert to screening suspense.

`ListHookDecisions` shows what the hook decided, and each decision is also an event, `screening.decision_recorded`.

## Why it works like this

Hooks and the other plugin contracts are in the book's [chapter 4](https://github.com/raphi011/cbs/blob/main/book/manuscript/04-products.md); screening in [chapter 6](https://github.com/raphi011/cbs/blob/main/book/manuscript/06-trust.md).
