# ADR 0006: Full-text search in the index

- Status: accepted
- Date: 2026-12-01

## Context

People and agents look up past work by what they remember of it: a word of the task title, a ticket key such as `BLA-733`, or something a handoff summary said. One query often spans several of these ("invoice export timezone": title words plus a summary word). The MCP server's `find_tasks` and CLI lookups need this to be fast and stable. The index is a fold of the event log ([ADR 0005](0005-index-fold.md)) and search has to follow it.

## Decision

- **FTS5 in `index.db`.** `modernc.org/sqlite` ships FTS5, so search stays pure Go. Both tables use `tokenize='unicode61 remove_diacritics 2'`, so `cafe` finds `café`.
- **One aggregated document per task** in `tasks_fts (task_id UNINDEXED, title, ticket_titles, summaries)`: the task's title; the key and title of each active ticket link, one per line; and the summary of every thread with a segment on the task (any segment, not only the thread's latest), one per line. A multi-word query matches when its words are spread over the fields. Lines are ordered by provider and key, and by harness and session, so a document depends only on the folded state.
- **Unattached threads** (a summary, no segment at all) are searchable through `threads_fts (harness UNINDEXED, session UNINDEXED, summary)`. A thread leaves it as soon as a segment attaches it to a task.
- **Ranking:** BM25 with column weights title `10.0`, ticket titles `5.0`, summaries `1.0`; a thread summary weighs as a task's summaries. Task and thread hits are merged by score; on a tie, tasks come before threads, then by task id, harness and session.
- **Sanitised queries.** User text is never passed to FTS5 as syntax. Each whitespace-separated word becomes a quoted phrase of its runs of letters, digits and marks; FTS5 ANDs the phrases. Punctuation inside a word only separates its parts, which must then be adjacent (`BLA-733` is the phrase `"BLA 733"`); quotes, `:`, `-`, `^`, parentheses and `AND`/`OR`/`NOT`/`NEAR` are plain text. A word ending in `*` is a prefix query. Text with no letters or digits matches nothing.
- **Kept current in the fold's transaction.** The fold records which tasks it touched (title, ticket links and unlinks, segments), which tickets got a new title (every task linked to them) and which threads got a summary or a segment (every task they have a segment on, and their unattached document). After applying a batch it rewrites exactly those documents, inside the same transaction as the tables they are derived from. `Rebuild` folds into empty tables and then populates both search tables in bulk.
- **`skein reindex`** runs `Rebuild` on `~/.skein/index.db` and prints the events, tasks and threads folded. It is the documented recovery path; `Sync` rebuilds on its own when it must.

## Consequences

- Search results do not depend on event order or batching: documents are derived from tables that do not, and BM25 statistics depend only on document contents.
- A ticket's new title costs one rewrite per task linked to it; a thread's summary, one per task it has a segment on. Both are small.
- FTS5 shadow tables are internal: the schema is dropped and recreated through the virtual tables, never the shadow tables.
- Vector or semantic search is not part of this; it can be added alongside without changing these tables.
