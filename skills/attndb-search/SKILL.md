---
name: attndb-search
description: >
  Search the user's personal document vault / knowledge corpus (indexed by attndb,
  exposed via the search_docs MCP tool) before answering from general knowledge or
  researching a topic from scratch. Use whenever a question might be covered by the
  user's own notes, prior research, decisions, or saved documents — people, projects,
  error codes, rationale, anything specific to them. Trigger it at the start of research
  to check whether the answer is already recorded, and any time the user asks about
  "my notes", "what we decided", "did I write down", or their own material.
---

# attndb-search — query the personal vault

attndb indexes the user's document vault (for the primary user, an Obsidian note
vault) and exposes two semantic searches with calibrated relevance scores, plus
`list_docs`, a plain directory listing (optionally glob-filtered) for when you
need to browse or check what exists rather than match on meaning. This skill is
about reaching for the right one at the right moment and reading the results
correctly.

**Which tool.**
- **`search_docs` — the default.** Answers "which of the user's notes cover
  this, and where in them". One result per document, so a single long note
  can't crowd out the others. Start here for anything content-shaped.
- **`search_passages` — specialized.** Answers "show me the best passages,
  wherever they are", with any number from one document. Use it when you need
  many specific passages, e.g. every place one long note discusses a topic.
  Not as a general search: one long note can fill every slot and hide the
  rest.
- **`list_docs` — not a search.** Answers "what files are here": browse a
  folder, confirm a document exists before creating it (e.g. today's log), find
  a path, or find what changed recently (it sorts by modification time). Don't
  use it to find content by topic.

For "latest" or "what did we do recently on X": `search_docs` for the topic,
then compare the results' `modified` times; `list_docs` if you need everything
recent regardless of topic. Search ranks by relevance, not date.

## When to search

- **Before researching anything from scratch.** If the user asks a question that
  their own corpus plausibly covers — a past decision, a project detail, prior
  research, a name, an error code — search the vault *first*. A confident prior
  answer is worth more than fresh general-knowledge guessing, and it avoids
  redoing work the user already recorded.
- Any time the user references their own material: "my notes on…", "what did we
  decide about…", "did I write down…", "the doc about…".
- Prefer a search over a guess about the user's *specific* situation. General
  facts you can answer directly; anything particular to them, check the vault.

Skip it for pure general knowledge with no plausible vault coverage, and for
transient conversational back-and-forth.

## How to phrase queries

- **Natural language, entity-rich.** Include the specific, distinctive terms:
  names, error codes, project names, distinctive nouns — specific terms retrieve
  far better than vague ones.
- It matches **meaning, not exact keywords** — paraphrase the concept rather than
  guessing the exact wording the note used.
- One focused question per search. If you have several angles, run several
  searches rather than one broad one.

## Parameters

- `query` — the natural-language query.
- `k` — max results (documents for `search_docs`, passages for
  `search_passages`). Use **3–5** for a focused answer; go larger (10+) only
  when you're deliberately surveying what exists on a topic.
- `min` — drop results below this calibrated score. Use it when a wrong answer is
  costly (you'd rather get "nothing" than a weak hit). Omit to use the server
  default.
- `per_doc` (`search_docs` only) — matches shown per document (default 3).
  Raise it to see more of one document's relevant passages.

## Reading the results — the important part

**`search_docs`** returns one entry per document: its `path`, `modified` time,
a **calibrated** `score` (its best match), `matches` with a per-pass breakdown
in `pass_hits`, and `top`, its best located matches (line range, section
`heading`, snippet).
- `pass_hits` says what kind of evidence there is: `tok-section` (token-level
  hits inside a section) and `para` (paragraphs) point at specific text; `doc`
  is whole-document similarity. A document with only a `doc` hit is topically
  related but has no specific passage, and its `top` is empty: weak evidence.
- `top` can be enough to answer from, but usually it tells you where to read.

**`search_passages`** returns **spans**: each hit is a file path, the line range
it matched (`start_line`/`end_line`), a **calibrated** score, and a snippet.

Both use the same score scale.

- **Scores are calibrated.** A **low top score means there is no confident
  match.** When that happens, say "I didn't find anything relevant in your vault"
  rather than dressing up a weak hit as if it answered the question. Don't
  over-trust a marginal result.
- A strong top hit is a genuine grounding signal — use it.

## Chaining to full context

A snippet is a fragment. For real synthesis — summarizing a note, quoting
accurately, understanding surrounding context — **open the cited file** rather
than answering from the snippet alone.

Use **`read_doc`** with the hit's `path`, passing a match's `start_line` as
`offset` to land on the matched region. It needs no host filesystem access, so it works from
any MCP client. It returns text **verbatim** and reports the range separately as
`start_line`/`end_line`/`total_lines` — so if you go on to change the document,
what you read can be handed straight to `edit_doc` as `old_string`.

## Always cite

Cite the **path** and line for anything you draw from the vault, so the user can
open the source and verify. Grounded-and-cited beats confident-and-vague.
