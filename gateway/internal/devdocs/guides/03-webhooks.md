# Webhooks

The Gateway sends the tenant's events to the endpoints it registered, as signed JSON. This guide adds an endpoint and verifies what arrives.

## Get a token for the edge

The webhook operations (`cbs.gateway.v1.WebhookService`) are at the Gateway's edge, the address `make run` prints as **Docs** without `/docs/`. The caller is a machine, not a user: it gets an access token with the OAuth client-credentials grant. In `make run` the client is `channel-a`, secret `channel-a-dev-secret`, and the Gateway gives it the tenant and the scopes `webhooks:read` and `webhooks:write`.

<!-- sample: machine-token -->

The scopes: `webhooks:read` for `ListEndpoints` and `ListParked`; `webhooks:write` for `AddEndpoint`, `DisableEndpoint` and `Replay`; `webhooks:restricted`, on top of `webhooks:write`, for an endpoint that gets personal fields. No scope includes another.

## Add an endpoint

An endpoint is an https URL at a public address. The Gateway of `make run` also takes http and private addresses, for a receiver on your machine.

<!-- sample: add-endpoint -->

The endpoint gets the events read from now on. Without `restricted` it gets them without personal data; a restricted endpoint gets the personal fields in clear.

## Receive and verify

A delivery is a `POST` of one event, the JSON form of `cbs.events.v1.Event`, with these headers (the reference has it as the webhook **Event**):

| Header | |
|---|---|
| `Webhook-Id` | the event's id: the same on every attempt |
| `Webhook-Timestamp` | when this attempt was made, in seconds since the Unix epoch |
| `Webhook-Signature` | `v1a,` and the base64 of an Ed25519 signature over `<Webhook-Id>.<Webhook-Timestamp>.<body>` |
| `Webhook-Key-Id` | the id of the endpoint's signing key |

Verify the signature with the endpoint's public key before anything else, and refuse a timestamp that is not of the last minutes. Answer 2xx once the event is stored:

<!-- sample: receive -->

## What happens on a failure

Any answer other than 2xx, a redirect too, is a failed attempt: the Gateway tries again with growing waits, for about a day. Events of one account arrive in their order, so a failed one holds back the later events of its account for that endpoint. After the last attempt the stream is parked: `ListParked` shows it, and `Replay` sends it again once the receiver is fixed.

An event can arrive more than once. Keep the `Webhook-Id`s you have stored and skip a repeat.

## Why it works like this

Events, their order and delivery are in the book's [chapter 5](https://github.com/raphi011/cbs/blob/main/book/manuscript/05-events.md); personal data and the restricted form in [chapter 6](https://github.com/raphi011/cbs/blob/main/book/manuscript/06-trust.md).
