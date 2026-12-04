# Multi-asset: fiat, crypto and beyond {#ch-assets}

There is no "currency" field anywhere. There is an asset id, and fiat is one asset class among several.

**Asset registry.** One row per asset in the ledger: id, code, class (fiat, crypto, security, points), scale, calendar, status. The scale never changes once the asset exists. Core keeps a copy of the scale. An asset has no rounding rule and no minimum amount. Rounding belongs to the calculation that produces an amount: a product block for interest and fees, the tax provider for withholding, the operation for a conversion or a revaluation. The ledger takes integers and never rounds. A minimum belongs to a network (a dust limit) or a product (a limit). Adding an asset is a data change, not a deploy.

**Amount representation.** An integer count of the smallest unit, plus the asset id. Scale comes from the registry: EUR 2, JPY 0, BTC 8, ETH 18. A signed 64-bit integer holds only about 9.2 ETH at 18 decimals, so amounts are `numeric(38,0)` in storage, arbitrary-precision integers in code and strings in APIs. No floats anywhere.

**One asset per ledger account.** A customer-facing "multi-currency account" is a Core-level container holding one ledger account per asset. The ledger stays simple and invariant 1 holds per asset.

**Conversion.** An FX or crypto trade is one transaction with four postings through per-asset position accounts:

| Account | Asset | Debit | Credit |
| --- | --- | --- | --- |
| Customer EUR | EUR | 1,000.00 |  |
| FX position EUR | EUR |  | 1,000.00 |
| FX position USD | USD | 1,080.00 |  |
| Customer USD | USD |  | 1,080.00 |

: The four postings of a conversion {#tbl-conversion .keep}

The figures are illustrative. The rate and its source are recorded on the transaction; a rate provider plugin supplies them. Position account balances are the bank's open exposure. Revaluation is a periodic posting, driven from outside the ledger.

[](#fig-conversion) draws the same four postings as money movements. Nothing crosses from one asset to the other: each asset balances on its own, and the two position accounts are left holding the bank's exposure.

![A conversion as two balanced legs, one per asset. The dashed line is the rate lookup.](figures/conversion.png){#fig-conversion width=82% alt="Diagram of a conversion. In the euro leg, 1,000 euro moves from the customer's euro account to the euro position account. In the dollar leg, 1,080 dollars move from the dollar position account to the customer's dollar account. A rate provider supplies the rate."}

**Crypto.** The ledger records claims, not chain state. A chain is a payment rail and a custodian is a provider.

- Customer balances live in the ledger. Keys live with the custody provider, in omnibus or segregated wallets.
- One internal custody-mirror account per wallet. A reconciliation job compares it to the custodian or chain balance and raises a break event on mismatch.
- Deposit: an incoming hold on detection, captured into the booked credit after N confirmations, released if the deposit drops out. N is configured per asset and network.
- Withdrawal: hold, broadcast, capture on confirmation, release on failure.
- Network fees are a separate posting and may be in a different asset, for example ETH gas on a USDC transfer.
- A chain reorganisation is handled as a reversal.
- The same token on several networks is one asset with several rails, as set out below.

**The same cryptocurrency on different networks.** Yes, this needs explicit handling. The model separates the asset (what the customer is owed) from the network (how it moves).

| Case | Example | Treatment |
| --- | --- | --- |
| One issuer, native on several networks | USDC on Ethereum and Solana | One asset. The issuer redeems either at par, so the customer's claim is the same |
| Bridged or wrapped version | Wrapped BTC, a bridged stablecoin | Separate asset. It is a claim on a bridge or wrapper with its own failure risk |
| Second transport layer for the same asset | BTC on-chain and over Lightning | One asset, two rails |

: One token on several networks {#tbl-networks .stack}

How it works in the books:

- Customer ledger accounts are per asset and carry no network.
- Custody-mirror accounts are per asset, network and wallet. Their sum equals what the bank holds; customer balances are what it owes.
- A deposit or withdrawal names its network. Network, address and chain transaction id are metadata on the ledger transaction.
- Each asset-network pair has its own configuration: enabled or disabled, confirmation depth, minimum amount, withdrawal fee, fee asset.

[](#fig-networks) shows the split. The customer has one account in the asset. The bank has one custody-mirror account per network, and deposits and withdrawals move through the mirror of the network they use. Treasury moves inventory from one network to another through an in-transit account.

![One customer asset, one custody mirror per network. Dashed lines are treasury rebalancing.](figures/networks.png){#fig-networks width=81% alt="Diagram. One customer account in a token sits above two custody-mirror accounts, one per network. Deposits and withdrawals connect the customer account to each mirror. The two mirrors are connected through an in-transit account for rebalancing."}

What this creates, and how each is handled:

- **Inventory drift.** Customers deposit on a cheap network and withdraw on another, so one network runs dry while the total still matches. Treasury rebalances with a transaction between two custody-mirror accounts through an in-transit account; the cost posts to expense.
- **Withdrawal availability per network.** This is a liquidity check by the custody adapter, not a balance check on the customer. The customer's hold succeeds; the adapter queues or rejects if the network's inventory is short.
- **Gas inventory.** Moving a token needs the network's native coin. The bank holds its own accounts in those assets and posts network fees from them.
- **A network halts or an issuer freezes one chain.** Disable that asset-network pair. Customer balances are untouched; other rails keep working.
- **Fungibility breaks for good**, for example a bridge failure. Because assets are data, the affected holdings are moved by a migration transaction into a new, separate asset.
- **Deposits on an unsupported network.** The adapter books them to a suspense account for manual handling; they never reach a customer account automatically.
- **Reconciliation** runs per asset, network and wallet.

**What varies per asset is configuration:** interest eligibility, day-count convention, cut-off calendar (crypto runs 24/7 with no banking holidays). Confirmation depth and transfer minimums are per asset and network.

**Interest and fees.** Accruals are kept at higher precision than the asset scale and rounded only when posted.

**Valuation.** Converting balances to a reporting currency is a read-side concern. Postings never store an equivalent value, except the rate snapshot on a conversion.
