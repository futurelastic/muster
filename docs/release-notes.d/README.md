# Unreleased release notes

One file per entry, so that two branches that each add one merge without a
conflict (muster #986). Add yours as `<issue>-<slug>.md`, holding the one entry
and nothing else, as it will read in [`../release-notes.md`](../release-notes.md):

```markdown
- **What changed, in one sentence** (muster #123, which runtime). What it did
  before, what it does now. **What to do:** what an adopter changes, or nothing.
```

Everything here is unreleased. After a final, `scripts/release-notes-guard.sh
--file` moves the entries it carries under its heading and removes their files.
