# The customer transaction feed {#ch-feed}

The list of transactions in the customer's app is the most-read view of the bank and the one the core does not serve. It is a read model outside the core, owned by the channel side, fed by events and rebuilt from the query API. The core holds the bank's record of each movement; the feed adds what the customer wants to see and the core never holds.

## Why it is not the core's query API

A card payment shows the problem. At the terminal the card processor authorises it and asks the core for a hold of the amount. The merchant's name, category code, location, the amount in the terminal's currency and the authorisation code stay with the processor: the core's hold carries the amount and the processor's authorisation id as its external reference. Days later the clearing arrives, the adapter captures the hold, and only then does the posting carry the merchant as metadata, because the statement needs it.

So the line the customer sees in the first days exists in no core table. Logos, cleaned merchant names and spending categories exist in no core table at any time; they change weekly, are not the bank's record and never appear on a statement. A list served from the core would show "Authorisation 4711, 23.80 EUR" until clearing.

| Data | Source | In the core? |
| --- | --- | --- |
| Booked entry: amount, dates, type code, balance after | Ledger posting | Yes |
| Remittance data: counterparty, identifier, reference text, merchant at clearing | Transaction metadata, written by the rail adapter | Yes |
| Pending amount, expiry, kind, reason | Ledger hold | Yes |
| Authorisation details: merchant, category code, terminal amount and currency, auth code | Card processor, published by the card adapter as `card.authorised` | No |
| Enrichment: cleaned name, logo, category, location | Enrichment service, keyed by the processor's merchant id or the counterparty identifier | No |
| The customer's own notes, tags and category changes | The feed | No |

: What a feed line is made of {#tbl-feed-sources .stack}

## What the core provides

The feed is a client of the same contracts as any plugin. The core's part:

1. **Events.** `transaction.posted` and the `hold.*` events on the tenant's restricted topic, carrying the transaction's metadata with personal fields, the postings and the resulting balances. Each is keyed by account with the account's posting or hold sequence.
2. **Links.** A posting that captures a hold names the hold; a reversal names the transaction it reverses; a hold names the rail's id for it. The feed matches on ids, never on amount and date.
3. **Gapless sequences.** Postings on an account are numbered from 1 without gaps. A feed that receives sequence 12 after 10 knows it missed 11 and fetches it.
4. **The query API.** `ListTransactions` by sequence range, `ListHolds` and `GetBalance`, for gap repair, rebuilds and the balance at the top of the list.
5. **Redaction.** `transaction.metadata_redacted` names the transaction and field; the feed erases its copy.

## The feed's model

One line per customer-visible movement, keyed by account and by the core's id for it.

| State | Created by | Ends when |
| --- | --- | --- |
| Pending | `hold.created` of kind authorisation, joined with `card.authorised` or the payment it belongs to by the hold's external reference | The hold is captured, released or expires |
| Booked | `transaction.posted` on the account | Never; a reversal is a booked line of its own that points to it |
| Reserved | `hold.created` of kind earmark, seizure or collateral | The hold ends; shown with its reason, not as spending |

: Feed line states {#tbl-feed-states .stack}

**Pending to booked.** A capture's posting names the hold, so the booked line takes the pending line's place and inherits its authorisation details and enrichment. The rules that make it hold up in card traffic:

- The cleared amount may differ from the authorised one: a tip, a fuel pump that authorised 100 and cleared 43, a currency rate that moved. The booked line shows the cleared amount.
- A hold may be captured several times, as with split shipments. Each capture is a booked line; the pending line shrinks with each `hold.adjusted` or capture and goes when the hold ends.
- A released or expired hold removes the pending line. A clearing that arrives after expiry, or without any authorisation (an offline or forced posting), is a booked line with no pending line before it.
- A merchant name on the clearing replaces the one from the authorisation. Merchants often send a corrected name at clearing.

**Ordering.** Booked lines sort by booking time, pending lines by authorisation time, and the feed keeps the account's posting sequence to detect gaps. Events arrive in order per account, so the feed applies them in that order; across accounts there is no order and none is needed.

**Balance.** The balance at the top comes from the core, as `balance_after` on the newest event or from `GetBalance`. The feed never computes a balance from its lines, because a line it has not yet received would make the number wrong.

## Keeping it correct

The feed is a copy, and a copy drifts. Three mechanisms bring it back.

1. **Idempotent apply.** Events arrive at least once. A booked line is keyed by account and sequence, a pending line by hold id; applying an event twice changes nothing.
2. **Gap repair.** A sequence that skips triggers a fetch of the missing range from the query API. An account that has been quiet longer than its events should take is checked against `GetBalance`, which carries the newest sequence.
3. **Rebuild.** An account, or the whole feed, is rebuilt from the query API (entries from sequence 1 and the open holds) with enrichment applied again. The broker keeps events for days, not years; the ledger is the source of a rebuild.

A daily check compares, per account, the feed's newest sequence and balance with the ledger's closing snapshot. A mismatch is a reconciliation break of the feed, not of the ledger.

**Read-your-writes.** A payment the customer just sent must be on the list when the app returns to it. The command response carries the account's new sequence; the app backend passes it to the feed, which answers once it has applied that sequence, or fetches the entry from the query API with the sequence as a minimum.

## Access and personal data

- The customer authenticates to the channel, never to the core or the feed directly. The app backend passes the party id; the feed checks the party's role on the account from `account.party_role_changed` events, and Core checks it again on every query API call made on the party's behalf.
- A joint holder sees the account's full feed. A signatory or beneficiary sees what their role allows, which is a product rule carried on the role.
- The feed holds remittance data, which is personal data, under the same rules as the restricted topic it reads: named access, masking in its own staff tools, and erasure when the ledger redacts. Its retention can be shorter than the ledger's, for example 13 months online; older history is served from the query API and its archive.
- Enrichment is applied in the feed and never written back to the core. A wrong category is the feed's bug; a wrong amount is the ledger's.

## What is built on it

- **Push.** The feed is the natural place to send a notification for a new line, since it already joined the authorisation and enrichment.
- **Search and cross-account views.** Full-text search over references and merchants, and one list across a customer's accounts. Lines of different assets are listed together but never summed without a stated rate.
- **Categorisation and budgets**, built on the enrichment and the customer's own tags.

Statements, disputes and open-banking account access do not use the feed. They read the core's query API, because they must match the bank's record exactly; a disputed line is identified by the core's transaction id, which every booked line carries.
