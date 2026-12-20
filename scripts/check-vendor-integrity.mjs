#!/usr/bin/env node
// Offline final-tree integrity check for the vendored DSH web client.
//
// `scripts/vendor-dsh.mjs` mirrors the pristine npm packages and built shell,
// applies patches/*.patch in filename order, and then records the SHA-256 of
// every resulting file under vendor/dsh/{packages,web-shell} in
// vendor/dsh/INTEGRITY.json. This script recomputes those hashes from the
// current tree and fails on any mismatch, missing file, extra file, or
// malformed manifest. It proves the committed tree is exactly
// "pristine npm mirror + recorded patches" and that no inline edit slipped in.
//
// The check is pure Node.js filesystem/crypto work: no network, no fetch.
//
// Usage:
//   node scripts/check-vendor-integrity.mjs [--dir <vendor dir>] [--manifest <file>] [--quiet]
//
// Paths given on the command line are resolved relative to the current
// directory; the defaults are src/apps/client/vendor/dsh and its INTEGRITY.json
// resolved from the repository root. Exits non-zero on any problem.
import { createHash } from 'node:crypto'
import { existsSync, readFileSync, readdirSync, realpathSync } from 'node:fs'
import { join, relative, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'

const ROOT = resolve(import.meta.dirname, '..')
export const INTEGRITY_FILE = 'INTEGRITY.json'
export const INTEGRITY_ROOTS = ['packages', 'web-shell']
export const DEFAULT_VENDOR_DIR = join(ROOT, 'src/apps/client/vendor/dsh')

// Top-level entries allowed beside the hashed tree. Patches, the version
// manifest, this integrity manifest and the README are deliberately outside
// the hashed roots; any other top-level file or directory is an error.
const ALLOWED_TOP_LEVEL = new Set([...INTEGRITY_ROOTS, 'patches', 'VERSIONS.json', INTEGRITY_FILE, 'README.md'])
const SHA256_HEX = /^[0-9a-f]{64}$/

function sha256Buffer(buffer) {
  return createHash('sha256').update(buffer).digest('hex')
}

function sortEntries(a, b) {
  return a < b ? -1 : a > b ? 1 : 0
}

// Canonical aggregate hash over a { relativePath: sha256 } map. The hashing is
// order-independent (paths sort) and line-delimited with NUL separation so two
// different path sets cannot collide by concatenation.
export function canonicalTreeSha256(files) {
  const lines = Object.keys(files)
    .sort(sortEntries)
    .map((path) => `${path}\0${files[path]}\n`)
  return sha256Buffer(Buffer.from(lines.join(''), 'utf8'))
}

function collectFiles(dir, base, files, errors) {
  for (const entry of readdirSync(dir, { withFileTypes: true }).sort((a, b) => sortEntries(a.name, b.name))) {
    const full = join(dir, entry.name)
    if (entry.isDirectory()) {
      collectFiles(full, base, files, errors)
    } else if (entry.isFile()) {
      files.set(relative(base, full).replaceAll('\\', '/'), full)
    } else {
      errors.push(`unexpected non-regular file in vendored tree: ${relative(base, full).replaceAll('\\', '/')}`)
    }
  }
}

/**
 * Verify a vendored DSH tree against its integrity manifest.
 *
 * @param {object} [options]
 * @param {string} [options.dir] Vendored DSH directory; defaults to the repo copy.
 * @param {string} [options.manifestPath] Manifest file; defaults to `<dir>/INTEGRITY.json`.
 * @returns {{ ok: boolean, vendorDir: string, manifestFile: string, fileCount: number,
 *   totalBytes: number, treeSha256: string, errors: string[] }}
 */
export function verifyVendorIntegrity({ dir = DEFAULT_VENDOR_DIR, manifestPath } = {}) {
  const vendorDir = resolve(dir)
  const manifestFile = resolve(manifestPath ?? join(vendorDir, INTEGRITY_FILE))
  const errors = []
  const result = {
    ok: false,
    vendorDir,
    manifestFile,
    fileCount: 0,
    totalBytes: 0,
    treeSha256: '',
    errors,
  }

  let manifest
  try {
    manifest = JSON.parse(readFileSync(manifestFile, 'utf8'))
  } catch (error) {
    errors.push(`cannot read integrity manifest ${manifestFile}: ${error instanceof Error ? error.message : String(error)}`)
    return result
  }
  if (manifest === null || typeof manifest !== 'object' || Array.isArray(manifest)) {
    errors.push(`${INTEGRITY_FILE} must contain a JSON object`)
    return result
  }
  if (manifest.algorithm !== 'sha256') {
    errors.push(`${INTEGRITY_FILE} algorithm must be "sha256" (got ${JSON.stringify(manifest.algorithm)})`)
  }
  if (!Array.isArray(manifest.roots) || !INTEGRITY_ROOTS.every((root) => manifest.roots.includes(root))) {
    errors.push(`${INTEGRITY_FILE} roots must include ${INTEGRITY_ROOTS.join(' and ')}`)
  }
  if (manifest.files === null || typeof manifest.files !== 'object' || Array.isArray(manifest.files)) {
    errors.push(`${INTEGRITY_FILE} files must be an object of path -> sha256`)
    return result
  }

  const expected = manifest.files
  const expectedPaths = Object.keys(expected).sort(sortEntries)
  for (const path of expectedPaths) {
    const hash = expected[path]
    if (typeof hash !== 'string' || !SHA256_HEX.test(hash)) {
      errors.push(`${INTEGRITY_FILE} entry ${path} is not a sha256 hex digest`)
    }
    if (path.startsWith('/') || path.split('/').includes('..') || !INTEGRITY_ROOTS.some((root) => path.startsWith(`${root}/`))) {
      errors.push(`${INTEGRITY_FILE} entry ${path} is outside the vendored roots`)
    }
  }
  const expectedTree = canonicalTreeSha256(expected)
  if (manifest.treeSha256 !== expectedTree) {
    errors.push(`${INTEGRITY_FILE} treeSha256 does not match its files map (expected ${expectedTree}, recorded ${JSON.stringify(manifest.treeSha256)})`)
  }
  if (manifest.fileCount !== expectedPaths.length) {
    errors.push(`${INTEGRITY_FILE} fileCount ${JSON.stringify(manifest.fileCount)} does not match the ${expectedPaths.length} recorded files`)
  }

  const actual = new Map()
  if (!existsSync(vendorDir)) {
    errors.push(`vendored DSH directory does not exist: ${vendorDir}`)
    return result
  }
  for (const entry of readdirSync(vendorDir).sort(sortEntries)) {
    if (!ALLOWED_TOP_LEVEL.has(entry)) {
      errors.push(`unexpected top-level entry in ${vendorDir}: ${entry}`)
    }
  }
  for (const root of INTEGRITY_ROOTS) {
    const rootDir = join(vendorDir, root)
    if (!existsSync(rootDir)) {
      errors.push(`missing vendored directory: ${root}/`)
      continue
    }
    collectFiles(rootDir, vendorDir, actual, errors)
  }

  let totalBytes = 0
  for (const path of expectedPaths) {
    const actualFile = actual.get(path)
    if (actualFile === undefined) {
      errors.push(`missing vendored file: ${path}`)
      continue
    }
    const bytes = readFileSync(actualFile)
    totalBytes += bytes.length
    const actualHash = sha256Buffer(bytes)
    if (actualHash !== expected[path]) {
      errors.push(`hash mismatch: ${path} (recorded ${String(expected[path]).slice(0, 12)}, actual ${actualHash.slice(0, 12)})`)
    }
  }
  for (const path of [...actual.keys()].sort(sortEntries)) {
    if (!(path in expected)) errors.push(`unrecorded extra file: ${path}`)
  }
  if (manifest.totalBytes !== totalBytes) {
    errors.push(`${INTEGRITY_FILE} totalBytes ${JSON.stringify(manifest.totalBytes)} does not match the current tree (${totalBytes})`)
  }

  result.fileCount = expectedPaths.length
  result.totalBytes = totalBytes
  result.treeSha256 = expectedTree
  result.ok = errors.length === 0
  return result
}

const USAGE = [
  'Usage: node scripts/check-vendor-integrity.mjs [--dir <vendor dir>] [--manifest <file>] [--quiet]',
  '',
  'Recomputes SHA-256 for every file under <dir>/packages and <dir>/web-shell',
  'and compares it with INTEGRITY.json (default: <dir>/INTEGRITY.json). Fails on',
  'any hash mismatch, missing file, extra file, or unexpected top-level entry.',
  'Offline: reads only the local tree.',
].join('\n')

function parseCli(argv) {
  const options = { quiet: false }
  for (let index = 0; index < argv.length; index += 1) {
    const flag = argv[index]
    if (flag === '--help' || flag === '-h') {
      console.log(USAGE)
      process.exit(0)
    }
    if (flag === '--quiet') {
      options.quiet = true
      continue
    }
    if (flag === '--dir' || flag === '--manifest') {
      const value = argv[index + 1]
      if (value === undefined || value.startsWith('--')) {
        console.error(`[vendor-integrity] ${flag} needs a value`)
        process.exit(1)
      }
      if (flag === '--dir') options.dir = resolve(process.cwd(), value)
      else options.manifestPath = resolve(process.cwd(), value)
      index += 1
      continue
    }
    console.error(`[vendor-integrity] unknown argument: ${flag}`)
    console.error(USAGE)
    process.exit(1)
  }
  return options
}

function isEntryPoint() {
  if (process.argv[1] === undefined) return false
  try {
    return realpathSync(fileURLToPath(import.meta.url)) === realpathSync(resolve(process.argv[1]))
  } catch {
    return false
  }
}

if (isEntryPoint()) {
  const options = parseCli(process.argv.slice(2))
  const result = verifyVendorIntegrity(options)
  if (result.ok) {
    if (!options.quiet) {
      console.log(`vendor integrity OK: ${result.fileCount} files, ${result.totalBytes} bytes, tree sha256 ${result.treeSha256}`)
    }
    process.exit(0)
  }
  const shown = result.errors.slice(0, 50)
  for (const error of shown) console.error(`[vendor-integrity] ${error}`)
  if (result.errors.length > shown.length) {
    console.error(`[vendor-integrity] ... and ${result.errors.length - shown.length} more`)
  }
  console.error(`[vendor-integrity] FAILED: ${result.errors.length} problem(s) in ${result.vendorDir}`)
  console.error('[vendor-integrity] Any change under packages/ or web-shell/ must be delivered as a patch under patches/ and recorded with `node scripts/vendor-dsh.mjs --integrity-only` (or a full mirror); never edit vendored files inline.')
  process.exit(1)
}
