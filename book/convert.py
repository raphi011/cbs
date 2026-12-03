#!/usr/bin/env python3
"""Turn source.md (the exported design doc) into the chapter files of the manuscript.

Usage: convert.py source.md manuscript_dir
Fails loudly when a section, table or anchor of the source is not accounted for.
"""
import re
import sys
from pathlib import Path

src_path, out = Path(sys.argv[1]), Path(sys.argv[2])
src = src_path.read_text()

# --- split into sections at "## " -------------------------------------------
parts = re.split(r"^## (.+)$", src, flags=re.M)
sections = {parts[i].strip(): parts[i + 1].strip() + "\n" for i in range(1, len(parts), 2)}

CHAPTERS = [
    ("overview", "Overview", [
        "Summary",
        "Scope: what is core and what is not",
        "Service cut: three deployables",
    ]),
    ("ledger", "The ledger", [
        "Ledger model",
        "Balances, day close and interest accrual",
        "Holds, seizures, limits and protected accounts",
    ]),
    ("assets", "Multi-asset: fiat, crypto and beyond", ["Multi-asset: fiat, crypto and beyond"]),
    ("products", "Products and extension points", ["Configurability", "Pluggability"]),
    ("events", "Events", ["Events"]),
    ("trust", "Audit, compliance and security", [
        "Audit and compliance",
        "Security and trust boundaries",
    ]),
    ("data", "Reporting and customer data access", [
        "Reporting and data warehouse",
        "Statements and transaction access",
    ]),
    ("banking", "Banking operations", [
        "Account and product lifecycle edge cases",
        "Payment mechanics the core must support",
        "Accounting close and legal entities",
    ]),
    ("production", "Running it in production", [
        "Cross-cutting decisions",
        "Availability, recovery and capacity",
        "Deployment, schema change and data lifecycle",
        "Observability and operations tooling",
        "Testing and assurance",
        "Tenancy operations and API lifecycle",
        "Operational resilience and outsourcing",
    ]),
    ("migration", "Legacy migration and cutover", ["Legacy migration and cutover"]),
    ("roadmap", "Getting there", [
        "Production readiness gaps",
        "Build order, open decisions, risks",
    ]),
]

used = [s for _, _, ss in CHAPTERS for s in ss]
missing = set(sections) - set(used)
unknown = set(used) - set(sections)
if missing or unknown:
    sys.exit(f"sections not placed: {sorted(missing)}; not in source: {sorted(unknown)}")

# --- table captions, keyed by header row ------------------------------------
CAPTIONS = {
    "| Capability | In core? | Reason |": ("What belongs in the core", "tbl-scope"),
    "| Capability | Decision | Why |": ("Borderline capabilities, decided", "tbl-borderline .stack"),
    "| Service | Owns | Why it is separate |": ("The three services", "tbl-services .stack"),
    "| Balance | Definition | Held in | Used for |": ("Balance types", "tbl-balances .stack"),
    "| Restriction | Example | Built from |": ("How each spending restriction is built", "tbl-restrictions .stack"),
    "| Step | Booked | Allowance | Hold | Available |":
        ("A month on a protected account, allowance 1,500, claim 5,000", "tbl-protected .keep"),
    "| Account | Asset | Debit | Credit |": ("The four postings of a conversion", "tbl-conversion .keep"),
    "| Case | Example | Treatment |": ("One token on several networks", "tbl-networks .stack"),
    "| Layer | What it holds | Changed by | Form |": ("The five configuration layers", "tbl-config .stack"),
    "| Contract | Direction | Guarantee | Used for |": ("The four plugin contracts", "tbl-contracts .stack"),
    "| Domain | Events | Emitted by |": ("Event catalogue", "tbl-events .stack"),
    "| Source | Volume driver | How it is published |": ("Where events are published from", "tbl-outbox .stack"),
    "| Requirement | Core provides | Plugin does |": ("Compliance duties, core and plugin", "tbl-compliance .stack"),
    "| Need | Example | Served from | Freshness |": ("Three kinds of read", "tbl-reads .stack"),
    "| Principal | Authenticates with | Authorised by | Reaches |": ("Principals", "tbl-principals"),
    "| Threat | Control |": ("Threats and controls", "tbl-threats .stack"),
    "| Component | Zone failure | Region failure | Reason |": ("Proposed recovery targets", "tbl-recovery .stack"),
    "| Failure | What still works | What stops |": ("Degraded modes", "tbl-degraded .stack"),
    "| Measure | Proposed target |": ("Proposed capacity targets", "tbl-capacity"),
    "| Data | Hot store | Then | Deleted |": ("Data lifecycle by record type", "tbl-lifecycle .stack"),
    "| Signal | Alert when | Why |": ("Financial alert signals", "tbl-signals .stack"),
    "| Queue | Fills when | Repair |": ("Repair queues", "tbl-queues .stack"),
    "| Layer | What it proves | How |": ("Test layers", "tbl-tests .stack"),
    "| Case | Treatment in the core | Left to plugins or law |": ("Lifecycle edge cases", "tbl-edge-cases .stack"),
    "| Account | Represents | Reconciled against |": ("Internal accounts behind a rail", "tbl-rail-accounts .stack"),
    "| Mechanism | Who starts it | Core treatment |": ("Ways to undo a payment", "tbl-undo .stack"),
    "| Topic | Core | General ledger, outside |": ("Accounting work, core and general ledger", "tbl-accounting .stack"),
    "| Item | Approach |": ("What a migration carries over", "tbl-migration .stack"),
    "| Concern | Position |": ("Tenant isolation in operation", "tbl-isolation .stack"),
    "| Expectation, in general terms | What the platform provides |":
        ("Resilience expectations and platform evidence", "tbl-resilience .stack"),
    "| Gap | Why it matters | Now covered in | Still undecided |":
        ("Production readiness gaps, most blocking first", "tbl-gaps .stack"),
}
caption_hits = set()


def caption_tables(text: str) -> str:
    lines, out_lines, i = text.split("\n"), [], 0
    while i < len(lines):
        line = lines[i]
        if line.startswith("|") and i + 1 < len(lines) and re.match(r"^\|[ :|-]+\|$", lines[i + 1]):
            if line not in CAPTIONS:
                sys.exit(f"table without caption: {line}")
            caption_hits.add(line)
            while i < len(lines) and lines[i].startswith("|"):
                out_lines.append(lines[i])
                i += 1
            cap, ident = CAPTIONS[line]
            out_lines += ["", f": {cap} {{#{ident}}}"]
            continue
        out_lines.append(line)
        i += 1
    return "\n".join(out_lines)


# --- exact replacements: formulas, stale text, placeholder -------------------
REPLACE = [
    ("```latex\naccrual_D = balance_D \\times rate_D \\times \\frac{days}{basis}\n```",
     "$$\\text{accrual}_D = \\text{balance}_D \\times \\text{rate}_D \\times "
     "\\frac{\\text{days}}{\\text{basis}}$$\n\n"
     "Here the balance is the value-dated closing balance of day D, the rate is that day's "
     "annual rate, days is the number of days the accrual covers, and basis is the day-count "
     "basis, for example 365."),
    ("```latex\nreserve = \\min(remaining\\ claim,\\ \\max(0,\\ booked - remaining\\ allowance))\n```",
     "$$\\begin{aligned}\\text{reserve} = \\min(&\\text{remaining claim},\\\\ "
     "&\\max(0,\\ \\text{booked} - \\text{allowance left}))\\end{aligned}$$\n\n"
     "In words: reserve everything above the allowance still unused this month, but never "
     "more than what is left of the claim."),
    # short headers: a wrapped header row splits across pages
    ("| Step | Booked | Remaining allowance | Seizure hold | Available |",
     "| Step | Booked | Allowance | Hold | Available |"),
    ("| Reference only |", "| Id only |"),
    # the doc's own delivery rules say replay never comes from the outbox
    ("Events are republished from the outbox; consumers deduplicate",
     "The relay resumes from its last confirmed log position; consumers deduplicate"),
    ("Tokenise display data in a separate store, or accept it as financial record data under retention law",
     "Erasure requests from counterparties who are not customers"),
]

# --- figures: (anchor text, where, block) ------------------------------------
def fig(name, ident, caption, alt, width):
    return f'![{caption}](figures/{name}.png){{#{ident} width={width}% alt="{alt}"}}'


FIGURES = [
    ("&#91;embedded content: service architecture · 3 services, 4 plugin groups\\]", "replace",
     "[](#fig-architecture) shows the three services and what surrounds them. Channels and "
     "back-office tools send commands to Core. Core sends posting and hold commands to the "
     "Ledger, which calls nobody. Both publish events through the Integration Gateway, which "
     "also carries Core's calls to screening hooks and provider ports. The warehouse and other "
     "event consumers only receive; rails and providers also send commands back.\n\n"
     + fig("architecture", "fig-architecture",
           "The three services and the four groups of plugins. Dashed lines are asynchronous events.",
           "Architecture diagram. Channels and back office call Core. Core calls the Ledger. "
           "Core and Ledger publish through the Integration Gateway, which connects the warehouse, "
           "event consumers, screening and rails and providers.", 100)),
    ("Candidates for a fourth service later", "after-paragraph",
     "**The path of one command.** [](#fig-command-path) follows a debit from the channel to "
     "the published event. Core records an intent before it calls anything. Pre-commit hooks "
     "may veto; a veto is recorded and nothing reaches the Ledger. Otherwise the Ledger checks "
     "the balance constraints and posts in one database transaction, Core records the outcome, "
     "and the event follows asynchronously. If Core crashes between intent and outcome, a "
     "recovery job repeats the Ledger call with the same idempotency key.\n\n"
     + fig("command-path", "fig-command-path",
           "One command from channel to event. The dashed step happens after the response.",
           "Flow chart. The channel sends a command with an idempotency key. Core records an "
           "intent and asks the hooks. On a veto the command is rejected and the decision "
           "recorded. Otherwise the Ledger checks and posts, Core records the outcome, and "
           "events are published.", 60)),
    ("The sweep flag exists for one reason.", "before-paragraph",
     "[](#fig-hold-lifecycle) shows the life of a hold. Creating it is checked like a debit. "
     "While open it can be adjusted. It ends in exactly one of three ways: captured into a "
     "posting, in part or in full; released; or expired, which applies to authorisation holds "
     "only.\n\n"
     + fig("hold-lifecycle", "fig-hold-lifecycle",
           "The life of a hold. Expiry applies to authorisation holds only.",
           "State diagram. A hold is created and open. From open it can be adjusted and stay "
           "open, or end as captured, released or expired.", 84)),
    ("**Crypto.** The ledger records claims", "before-paragraph",
     "[](#fig-conversion) draws the same four postings as money movements. Nothing crosses "
     "from one asset to the other: each asset balances on its own, and the two position "
     "accounts are left holding the bank's exposure.\n\n"
     + fig("conversion", "fig-conversion",
           "A conversion as two balanced legs, one per asset. The dashed line is the rate lookup.",
           "Diagram of a conversion. In the euro leg, 1,000 euro moves from the customer's euro "
           "account to the euro position account. In the dollar leg, 1,080 dollars move from the "
           "dollar position account to the customer's dollar account. A rate provider supplies "
           "the rate.", 82)),
    ("What this creates, and how each is handled:", "before-paragraph",
     "[](#fig-networks) shows the split. The customer has one account in the asset. The bank "
     "has one custody-mirror account per network, and deposits and withdrawals move through "
     "the mirror of the network they use. Treasury moves inventory from one network to another "
     "through an in-transit account.\n\n"
     + fig("networks", "fig-networks",
           "One customer asset, one custody mirror per network. Dashed lines are treasury rebalancing.",
           "Diagram. One customer account in a token sits above two custody-mirror accounts, one "
           "per network. Deposits and withdrawals connect the customer account to each mirror. "
           "The two mirrors are connected through an in-transit account for rebalancing.", 81)),
    ("Illustrative month, allowance 1,500, claim 5,000:", "before-paragraph",
     "[](#fig-protected) shows the cycle. A credit is swept into the seizure hold in the same "
     "transaction. Core then recomputes the reserve and releases whatever exceeds it, so the "
     "customer can spend the allowance. After the waiting period the reserve is paid to the "
     "creditor. At the start of each month the allowance resets and the reserve is computed "
     "again.\n\n"
     + fig("protected", "fig-protected",
           "The reserve cycle on a protected account. The dashed line is the monthly reset.",
           "Flow chart. A credit arrives and is swept into the seizure hold. Core recomputes the "
           "reserve and releases the amount above it. The customer spends from the allowance. "
           "After the waiting period the reserve is paid out to the creditor. Each month the "
           "allowance resets and the reserve is recomputed.", 84)),
    ("**Keeping the outbox small.**", "before-paragraph",
     "[](#fig-events) shows the publication path. Three kinds of table feed the database's "
     "write-ahead log: the Ledger's append-only tables, Core's accrual table and Core's outbox. "
     "The relay tails the log and publishes to the broker. From there events go to consumers, "
     "to webhooks for external plugins, and into the archive that serves replay.\n\n"
     + fig("events", "fig-events",
           "How events leave the databases. Cylinders are stores.",
           "Flow diagram. Ledger tables, the accrual table and the Core outbox feed the "
           "write-ahead log. A relay reads the log and publishes to the broker. The broker feeds "
           "consumers, webhooks and an archive.", 84)),
    ("Change-data-capture on the core's tables is the common shortcut", "before-paragraph",
     "[](#fig-warehouse) shows both feeds. Events land in a raw, immutable layer and are "
     "modelled into facts and dimensions, where party data from the customer master is joined "
     "in. The daily control snapshot from the Ledger does not feed the model; it is compared "
     "with it. Reports are built only from the modelled layer.\n\n"
     + fig("warehouse", "fig-warehouse",
           "The warehouse feed and its daily control. The dashed line is the comparison, not a data feed.",
           "Flow diagram. The event stream fills a raw layer, which is modelled into facts and "
           "dimensions together with party data from the customer master. The Ledger's daily "
           "control snapshot is compared with the model. Finance, regulatory and management "
           "reports are built from the model.", 95)),
    ("An outgoing payment is: hold on the customer", "after-paragraph",
     "[](#fig-payment) shows those three steps for an outgoing payment, and the way back when "
     "the rail rejects it before settlement.\n\n"
     + fig("payment", "fig-payment",
           "An outgoing payment through the settlement account. The dashed line is a reject before settlement.",
           "Flow diagram. Step one, a hold on the customer account. Step two, when the rail "
           "accepts, the amount is captured to the settlement account. Step three, when the "
           "scheme settles, it moves to the nostro mirror. A reject before settlement releases "
           "the hold or reverses the capture.", 55)),
]
fig_hits = set()


def place_figures(text: str) -> str:
    paras = text.split("\n\n")
    for anchor, where, block in FIGURES:
        for i, p in enumerate(paras):
            if anchor in p:
                fig_hits.add(anchor)
                if where == "replace":
                    paras[i] = block
                elif where == "before-paragraph":
                    paras.insert(i, block)
                else:
                    paras.insert(i + 1, block)
                break
    return "\n\n".join(paras)


def convert(text: str) -> str:
    text = fold_rank(text)
    for old, new in REPLACE:
        if old in text:
            text = text.replace(old, new)
            REPLACED.add(old)
    return caption_tables(place_figures(text))


def fold_rank(text: str) -> str:
    """Gaps table: drop the Rank column and prefix the gap with its rank."""
    text = text.replace("| Rank | Gap | Why it matters | Now covered in | Still undecided |\n| --- | --- | --- | --- | --- |",
                        "| Gap | Why it matters | Now covered in | Still undecided |\n| --- | --- | --- | --- |")
    return re.sub(r"^\| (\d+) \| ", lambda m: f"| {m.group(1)}. ", text, flags=re.M)


REPLACED = set()
out.mkdir(parents=True, exist_ok=True)
for old in out.glob("[0-9][0-9]-*.md"):
    if not old.name.startswith("00-"):
        old.unlink()

for n, (slug, title, names) in enumerate(CHAPTERS, start=1):
    body = [f"# {title} {{#ch-{slug}}}", ""]
    for name in names:
        text = convert(sections[name])
        if name == "Summary" or (len(names) == 1 and name == title):
            body.append(text)  # chapter intro or single-section chapter: no extra heading
        else:
            body += [f"## {name}", "", text]
    (out / f"{n:02d}-{slug}.md").write_text("\n".join(body).rstrip() + "\n")

problems = []
if len(caption_hits) != len(CAPTIONS):
    problems.append(f"captions unused: {sorted(set(CAPTIONS) - caption_hits)}")
if len(fig_hits) != len(FIGURES):
    problems.append(f"figure anchors not found: {[a for a, _, _ in FIGURES if a not in fig_hits]}")
if len(REPLACED) != len(REPLACE):
    problems.append(f"replacements not found: {[o[:40] for o, _ in REPLACE if o not in REPLACED]}")
if problems:
    sys.exit("\n".join(problems))
print(f"{len(CHAPTERS)} chapters, {len(caption_hits)} tables, {len(fig_hits)} figures, "
      f"{len(REPLACED)} replacements")
