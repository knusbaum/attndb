# attndb

attndb is a private, self-hosted search index over your own documents — notes,
internal docs, a wiki export, an Obsidian vault — that plugs into your AI
assistant over MCP. Point it at a folder and it gives your assistant tools to
**search, read, write, and edit** those documents, kept in sync automatically as
files change. Only Markdown (`.md`) files are indexed and addressable, for now.

What makes it worth using over "just embed everything": matches localize to the
**exact passage** that answered the question, not just the document, and scores
are calibrated — searches return relevant passages across your entire document
corpus, allowing agents to quickly find the information they need.

AMD GPU container preparation: see the [MIGraphX image and validation contract](docs/gpu-container.md).
It is a separate, unvalidated candidate; the default container remains CPU-only.

## Quickstart

Requirements: Docker and Docker Compose. Nothing else —  the image build handles
all dependencies itself.

```
git clone <this repo> && cd attndb
cp .env.example .env        # then set ATTNDB_DOCS to the folder you want indexed
docker compose up -d
docker compose logs -f attndb
```

The first `up` builds the image, which includes converting the encoder models —
several minutes and a few GB of RAM, once. After that you have an MCP endpoint
at `http://localhost:8765` that indexes `ATTNDB_DOCS` and keeps it current as
files change.

### AMD GPU encoding on Linux

Build the native ONNX binary with `make onnx`. Install AMD's MIGraphX ONNX
Runtime plugin and its matching ROCm and ONNX Runtime libraries. Set
`ATTNDB_ORT_LIB` to that ONNX Runtime shared library and
`ATTNDB_MIGRAPHX_EP_LIB` to the plugin's `libmigraphx-ep.so`. Make their
dependencies visible to the dynamic loader. See [AMD's installation guide](https://rocm.docs.amd.com/projects/ai-ecosystem/en/latest/inference/onnxruntime.html).

```sh
./attndb serve -store qdrant -encoder onnx -provider migraphx -docs /path/to/vault
```

The provider runs ColBERT and both pooled passes in FP32 with ONNX Runtime CPU
fallback disabled. Startup prepares the query and document shapes and `serve`
keeps both sessions resident across reconciles. The pooled shapes respect
`ATTNDB_MAX_SINGLE_LEN` (default 8192). Set `ATTNDB_MIGRAPHX_CACHE_DIR` to a
writable directory to reuse compiled programs across processes. The cache
includes model weights and can take several GiB.

## Connect it to your AI assistant

**Claude Code:**
```
claude mcp add --transport http attndb http://localhost:8765 --scope user
```
`/mcp` inside a session shows the tools; `claude mcp remove attndb -s user` to
undo.

**Other MCP clients:** point them at the same URL (Streamable HTTP, no path
suffix). For a client that only speaks stdio, bridge with
`npx mcp-remote http://localhost:8765`.

Local development remains unauthenticated by default; keep it on `localhost`.
For remote access, enable the built-in **single-user OAuth** layer and put TLS
in front of it. It supports discovery, dynamic client registration, S256 PKCE,
shared-password browser approval, and persistent rotating tokens. Production
configuration stores only a salted bcrypt verifier; create it with
`attndb auth-hash -out <new-hash-file>` using hidden terminal prompts. Any partial
auth configuration fails startup rather than silently disabling protection.
See [MCP auth configuration](docs/mcp-auth.md) for flags, secret files, state
storage, local testing, and the future `https://attn.knusbaum.com/mcp` endpoint.
Authorization grants **all tools**, including writes/deletes; it is not the
[proposed multi-user model](docs/proposal-multi-user.md).

## What your assistant can do with it

| Tool | What it does |
|---|---|
| `search_docs(query, k?, min?, per_doc?)` | The default search. One result per document, ranked by its best match: a calibrated score, last-modified time, how many spans matched per retrieval pass, and its top matches (line range, section heading, snippet). A low top score means no confident match. |
| `search_passages(query, k?, min?)` | Passage-level search, for when you want specific passages rather than documents: matches ranked across all documents, any number from one document. |
| `list_docs(pattern?, limit?)` | List documents, optionally glob-filtered (`*`, `**`, `?`), most-recently-modified first. Browsing, not content search. |
| `read_doc(path, offset?, limit?)` | Read a document's exact text, paged. |
| `write_doc(path, content, append?)` | Create, overwrite, or (`append: true`) add to the end of a document. |
| `edit_doc(path, old_string, new_string, replace_all?)` | Exact-string replacement, for changing part of a document without rewriting it. |
| `delete_doc(path)` | Remove a document. |

A change made through these tools becomes searchable a moment later, not
instantly — the folder is the single source of truth, and the index is a
projection of it that also updates from any other change to the folder (a sync
client, a git pull, you editing a file directly).

## Get proactive search-and-capture behavior (optional, Claude Code)

Two skills teach an LLM to reach for the vault at the right moments — searching
it before researching a topic from scratch, and writing durable findings back
into it afterward:

```
ln -s "$PWD/skills/attndb-search"           ~/.claude/skills/attndb-search
ln -s "$PWD/skills/attndb-research-capture" ~/.claude/skills/attndb-research-capture
```

Pair with a standing instruction in `~/.claude/CLAUDE.md` so this happens
without being asked each time:

```markdown
## Vault: search first, capture after
1. Before researching a topic from scratch, call attndb `search_docs` first; on
   a confident match, `read_doc` it and use/extend it rather than redoing the
   work. Cite path:line.
2. After substantial research (multi-source work, a synthesized conclusion, a
   non-obvious answer that took real effort), record it: follow the
   `attndb-research-capture` skill to `write_doc` a durable note into `/Research/`
   (or `edit_doc` an existing one), then tell me one line about what you saved.
   Skip trivia and quick lookups.
```

## Configuration

Set these in `.env` (see `.env.example`); each has a working default so
`docker compose up -d` runs with none of them set.

| Variable | Default | What it is |
|---|---|---|
| `ATTNDB_DOCS` | `./vault` | the document tree to index and serve (`.md` files only) — the one setting worth changing |
| `ATTNDB_STATE` | `./attndb_state` | generated calibration, persisted across restarts |
| `QDRANT_STORAGE` | `./qdrant_storage` | Qdrant's data directory |
| `ATTNDB_PORT` | `8765` | host port for the MCP endpoint |
| `ATTNDB_NS` | `vault` | collection namespace — isolates this index from others sharing the same Qdrant |
| `ATTNDB_POLL` | `30s` | change-detection interval (a container has no native file-change events) |
| `ATTNDB_RESYNC` | `5m` | full-resync backstop for bulk/directory changes the poller can miss |
| `ATTNDB_MIN` | `0` | default relevance gate for `search_docs` and `search_passages` (`0` = no gate) |

## Further reading

- `docs/architecture.md` — how retrieval actually works (composable passes,
  per-token late-interaction scoring, calibration)
- `docs/building.md` — building without Docker: native ONNX encoders, Metal/
  CoreML acceleration, multi-arch images
- `docs/live-vault-index.md` — the live daemon's watch/reconcile/recalibration
  design
- `docs/proposal-multi-user.md` — exposing this beyond `localhost` (auth,
  reverse proxy)
- `docs/build-plan.md` — roadmap
