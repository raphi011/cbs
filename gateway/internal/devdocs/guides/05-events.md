# Consuming events

Every change of the tenant's accounts is an event, published to the tenant's topics at the broker (Kafka protocol). A consumer that needs every event, such as a data warehouse, reads the topic; one that needs a few pushed to it uses [webhooks](/docs/guides/webhooks).

## The topics

A tenant has two topics:

- `cbs.<tenant_id>.events`: every event, without personal data.
- `cbs.<tenant_id>.events.restricted`: every event, with the personal fields in clear. Read it only where personal data may be kept.

A message is a serialised `cbs.events.v1.Event` (protobuf binary). The envelope carries the event's id, its `type` (such as `account.opened`), the tenant, the aggregate it is about, its sequence, when it occurred, the command that caused it and who sent that. The payload is one of the messages listed under **Models** in the [API reference](/docs/reference): each field of the `Event`'s oneof is commented with its type.

In `make run` the broker is at `localhost:19092`, and the Redpanda Console on `http://localhost:8085` shows the topics.

## Read them

<!-- sample: consume -->

## Order and duplicates

- Order holds per message key: Core's events are keyed by the aggregate (an account, a hold), the Ledger's by the ledger account. There is no order across keys.
- `sequence` counts the events of an aggregate from 1 without a gap. A gap means an event is still to come; a sequence you have seen is a repeat.
- Delivery is at least once. Deduplicate on `event_id`.
- Amounts are integer strings in the asset's smallest unit. Payloads carry ids, never customer master data: read that through Core's API.

Within `schema_version` 1 the contract only gains fields and payloads. Skip a payload you do not know.

## Why it works like this

The event contract, the outbox and the relay are in the book's [chapter 5](https://github.com/raphi011/cbs/blob/main/book/manuscript/05-events.md).
