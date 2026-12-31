#!/usr/bin/env node
// Writes and checks the SHA-256 of the files a workflow job hands to a later job.
//
// The building job writes the hashes to a job output (not to the artifact store):
//   node scripts/artifact-checksums.mjs write <dir> [glob]
// prints "name=sha256;name=sha256" on one line, ready for $GITHUB_OUTPUT.
//
// The consuming job verifies the downloaded directory against that value before
// it runs, publishes or signs anything:
//   node scripts/artifact-checksums.mjs verify <dir> "<name=sha256;...>"
// A changed file, a missing file and an extra file each fail with a non-zero exit.
import { createHash } from 'node:crypto'
import { readdirSync, readFileSync } from 'node:fs'
import { join } from 'node:path'

function fail(message) {
  console.error(`artifact-checksums: ${message}`)
  process.exit(1)
}

function sha256(path) {
  return createHash('sha256').update(readFileSync(path)).digest('hex')
}

function patternRegex(pattern) {
  const escaped = pattern
    .split('*')
    .map((part) => part.replace(/[.+?^${}()|[\]\\]/g, '\\$&'))
    .join('.*')
  return new RegExp(`^${escaped}$`)
}

function filesIn(dir) {
  let entries
  try {
    entries = readdirSync(dir, { withFileTypes: true })
  } catch (err) {
    fail(`cannot read ${dir}: ${err.message}`)
  }
  for (const entry of entries) {
    if (!entry.isFile()) fail(`unexpected non-file entry in ${dir}: ${entry.name}`)
  }
  return entries.map((entry) => entry.name).sort()
}

function parseExpected(text) {
  const trimmed = String(text ?? '').trim()
  if (!trimmed) fail('the expected checksum list is empty')
  const expected = new Map()
  for (const entry of trimmed.split(';')) {
    const at = entry.indexOf('=')
    if (at <= 0) fail(`malformed checksum entry ${JSON.stringify(entry)}`)
    const name = entry.slice(0, at)
    const digest = entry.slice(at + 1)
    if (name === '.' || name === '..' || name.includes('/') || name.includes('\\')) {
      fail(`unsafe file name in the checksum list: ${JSON.stringify(name)}`)
    }
    if (!/^[0-9a-f]{64}$/.test(digest)) {
      fail(`malformed SHA-256 for ${name}: ${JSON.stringify(digest)}`)
    }
    if (expected.has(name)) fail(`duplicate checksum entry for ${name}`)
    expected.set(name, digest)
  }
  return expected
}

const [mode, dir, ...rest] = process.argv.slice(2)

if (mode === 'write') {
  if (!dir || rest.length > 1) fail('usage: write <dir> [glob]')
  const matches = patternRegex(rest[0] ?? '*')
  const names = filesIn(dir).filter((name) => matches.test(name))
  if (names.length === 0) fail(`no file in ${dir} matches ${rest[0] ?? '*'}`)
  process.stdout.write(names.map((name) => `${name}=${sha256(join(dir, name))}`).join(';'))
} else if (mode === 'verify') {
  if (!dir || rest.length !== 1) fail('usage: verify <dir> <expected>')
  const expected = parseExpected(rest[0])
  const names = filesIn(dir)
  const present = new Set(names)
  let failed = false
  for (const name of [...expected.keys()].sort()) {
    if (!present.has(name)) {
      console.error(`artifact-checksums: missing file ${name}`)
      failed = true
      continue
    }
    const got = sha256(join(dir, name))
    if (got !== expected.get(name)) {
      console.error(`artifact-checksums: changed file ${name}: expected ${expected.get(name)}, got ${got}`)
      failed = true
    }
  }
  for (const name of names) {
    if (!expected.has(name)) {
      console.error(`artifact-checksums: extra file ${name}`)
      failed = true
    }
  }
  if (failed) process.exit(1)
  console.log(`artifact-checksums: verified ${expected.size} files`)
} else {
  fail(`unknown mode ${JSON.stringify(mode)} (want write or verify)`)
}
