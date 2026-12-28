# 898. Each sub-task file is indexed, and a page reads them from one floor

**Status:** accepted (2026-12-27). Extends the offset index of muster #651 to the sub-task files of
[ADR 442](442-the-record-carries-tool-calls-sub-tasks-summaries-and-images-by-reference.md) and the backward read of
[ADR 529](529-the-record-is-read-backward-with-a-before-cursor.md).

## Context

A newest or `before=` page merges the conversation file with its sub-task files. Only the conversation file was
indexed, so every read scanned each sub-task file again, widening from its end until it held a page or reached its
start. A sub-task file usually holds fewer entries than a page, so that was the whole file.

An index that only copies the conversation's would not do. It answers "where do the newest `limit` entries begin",
which such a file has no answer to, and with many files it would still read `limit` entries from each to keep
`limit` in all.

## Decision

- Each sub-task file has its own index, named after its session's, and removed with it.
- A page asks every index first, then decides where each file is read from. The page's **floor** is the place of the
  `limit`-th newest entry across all files; a file is read from its first entry at or after it. A file with nothing
  there is not read.
- An index reproduces the plain reader, not an idealised order: the same window, the same place in the merge (the
  latest time up to that entry in the scan, since times go back), and the same entries left out (a repeated row, a
  call answered past the cursor). The plain reader is therefore the test oracle, over generated records.
- The index stays a hint. A scan that holds less than the index said widens the plain way.
- The files of one page are scanned a few at a time, at most eight.

## Rejected

- **Caching a page's entries.** It holds content in memory and must be invalidated; an offset cannot serve stale
  content, because every entry is still read from the file.
- **Skipping the decoding of lines that are no entry.** Their times place a message absorbed mid-turn, so skipping
  them would change the page.
- **Following fewer sub-task files.** It drops entries from the page.

## Consequences

- A warm page costs about the lines it takes, plus a 64 KiB fingerprint per file. With many sub-tasks running at
  once the page itself spans all of them, and that decoding is what remains.
- A cold read still classifies every followed file once.
- The index format is v4; an older copy on disk is rebuilt.
- The one difference from the plain reader: the conversation file's index has no window ceiling, as before.
