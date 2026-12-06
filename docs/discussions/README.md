# Discussions

Domain questions talked through with the user, each with what was concluded and what it means for this repository. They are for understanding how a real bank works and why the CBS is built as it is. One file per discussion, `NNN-topic.md`, numbered in order; never renumber, since other documents cite them as (disc. N).

A discussion is not the design. What it concludes reaches the book, `decisions.md`, `gaps.md` and `roadmap.md` only when the user agrees, in the change that does it; the file then says where it went. Until then the result is a proposal.

Unlike the other documents, a discussion is a record of what was said on a date and is not trimmed when the code moves on. When the design later differs, add a line under "Since" rather than rewriting the rest.

## Structure

Every file has these sections, in this order:

```markdown
# N. Title

Date: YYYY-MM-DD. Status: proposed | adopted (where) | superseded by disc. M.

## Question
What was asked, in one or two sentences, in the user's terms.

## Short answer
The conclusion in a few sentences, for a reader who stops here.

## How a bank does it
The domain: the terms, the parties, who carries which risk, and how real
systems split the work. No reference to this repository.

## Conclusions
The decisions reached, as numbered rules, each with its reason. Alternatives
that were rejected, and why, where it helps.

## What it means for CBS
- Today: what the code and the book already do, with paths and ids.
- To change: the book chapters, decisions, gaps and roadmap chunks that follow.

## Open
Questions left for later.

## Since
Empty at first; a dated line when the design moves on.
```
