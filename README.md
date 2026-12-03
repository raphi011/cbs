# A Pluggable Core Banking System

High-level design, written as a book.

- **Source of truth:** `book/manuscript/` — the chapter files, `book.yaml` and `diagrams/*.dot`. Edit these and nothing else.
- **Generated, not in git:** `book/manuscript/figures/` (rendered from `diagrams/`) and `book/out/` (the EPUB and page previews).

## Build

Needs pandoc 3.x, graphviz, librsvg, epubcheck and uv. `$SKILL` is the `scripts/` folder of the `ebook:epub` Claude skill.

```sh
"$SKILL/build.py" book/manuscript -o "book/out/A Pluggable Core Banking System.epub"
"$SKILL/validate.py" "book/out/A Pluggable Core Banking System.epub"
```
