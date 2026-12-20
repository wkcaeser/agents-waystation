#!/usr/bin/env node
// Mirror the DeepSeek Harness browser packages and built web shell that the
// fused Waystation client is built from.
//
// The vendored tree is committed; nothing is fetched at build or run time.
// Usage:
//   node scripts/vendor-dsh.mjs [--version 0.3.0-rc.3] [--out src/apps/client/vendor/dsh] [--patches-only] [--integrity-only]
//
// Output:
//   <out>/packages/<unscoped-package>/...   filtered npm tarball contents
//   <out>/web-shell/...                     built web-frontend assets + fonts
//   <out>/VERSIONS.json                     versions, hashes, sizes, graph
//   <out>/packages/... patched              patches/*.patch applied in filename order
//   <out>/INTEGRITY.json                    sha256 of every final tree file (after patches)
//
// The package set starts from ROOT_PACKAGES (the stock DSH UI rows the fused
// client loads) and follows every literal require() in each package's client
// bundle. Platform modules (provided by the shell or another graph row) and
// the AW-owned @deepseek-ai/dsh-api-gateway shim are not mirrored.
import { createHash } from 'node:crypto'
import { execFileSync } from 'node:child_process'
import { cpSync, existsSync, mkdirSync, readFileSync, readdirSync, realpathSync, rmSync, statSync, writeFileSync } from 'node:fs'
import { basename, dirname, join, relative, resolve } from 'node:path'
import { mkdtempSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { fileURLToPath } from 'node:url'
import { canonicalTreeSha256, INTEGRITY_FILE, INTEGRITY_ROOTS } from './check-vendor-integrity.mjs'

const ROOT = resolve(import.meta.dirname, '..')
const DEFAULT_VERSION = '0.3.0-rc.3'
const REGISTRY = 'https://registry.npmjs.org'
// The patches directory is committed beside the default mirror and is the
// single source of truth even when --out mirrors somewhere else.
const DEFAULT_OUT = resolve(ROOT, 'src/apps/client/vendor/dsh')
const PATCHES_DIR = join(DEFAULT_OUT, 'patches')
const PATCH_TARGET_PREFIX = 'src/apps/client/vendor/dsh/'

const args = process.argv.slice(2)
function argValue(flag) {
  const index = args.indexOf(flag)
  if (index === -1) return undefined
  const value = args[index + 1]
  if (value === undefined || value.startsWith('--')) {
    console.error(`[vendor-dsh] ${flag} needs a value`)
    process.exit(1)
  }
  return value
}
if (args.includes('--help') || args.includes('-h')) {
  console.log([
    'Usage: node scripts/vendor-dsh.mjs [--version <dsh version>] [--out <dir>] [--patches-only] [--integrity-only]',
    '',
    'Mirrors the DSH client packages and web shell from npm into <dir>, then applies',
    `every patches/*.patch from src/apps/client/vendor/dsh/patches in filename order`,
    `with "git apply" (patch paths are relative to the repository root; the script`,
    'can be invoked from any working directory). Patch failures exit non-zero.',
    `After patching it records the SHA-256 of every file under <out>/packages and`,
    `<out>/web-shell in <out>/${INTEGRITY_FILE} (after patches, no timestamps).`,
    '--patches-only skips the npm mirror and only applies the patches to an',
    'already-mirrored <dir>, then rewrites the integrity manifest.',
    '--integrity-only skips the npm mirror and patches and only rewrites the',
    'integrity manifest from the current tree (for example after a reviewed',
    'patch-only update); never use it to bless an unrecorded inline edit.',
  ].join('\n'))
  process.exit(0)
}

const VERSION = argValue('--version') ?? DEFAULT_VERSION
const OUT = resolve(ROOT, argValue('--out') ?? 'src/apps/client/vendor/dsh')
const PATCHES_ONLY = args.includes('--patches-only')
const INTEGRITY_ONLY = args.includes('--integrity-only')
const PACKAGES_OUT = join(OUT, 'packages')
const SHELL_OUT = join(OUT, 'web-shell')

// Stock UI graph roots loaded by src/apps/client/build.mjs. The build keeps a
// narrower capability scope than stock DSH Web (no plugins UI, model-selection
// package, slash-command package, schedules, terminals, deliverables, etc.).
const ROOT_PACKAGES = [
  'dsh-client-modules',
  'dsh-client-ui-react',
  'dsh-client-ui-slots',
  'dsh-client-ui-primitives',
  'dsh-client-ui-dockkit',
  'dsh-client-ui-renderer',
  'dsh-client-ui-theme',
  'dsh-client-locale',
  'dsh-client-shortcuts',
  'dsh-client-resources',
  'dsh-client-ui-layout',
  'dsh-client-ui-context-menu',
  'dsh-client-ui-session',
  'dsh-client-ui-session-status',
  'dsh-client-ui-responsive',
  'dsh-client-ui-workspace',
  'dsh-client-ui-sidebar',
  'dsh-client-file-upload',
  'dsh-client-ui-tool',
  'dsh-client-ui-file-drag',
  'dsh-client-ui-trajectory',
  'dsh-client-ui-settings',
  'dsh-client-ui-input-trigger',
  'dsh-client-ui-sidebar-right',
  'dsh-client-ui-conversation',
  'dsh-client-ui-chat',
  'dsh-client-ui-approval',
  'dsh-client-ui-attachment',
].map((short) => `@deepseek-ai/${short}`)

// Platform modules provided by the web shell (static table) or by another
// client package's `provides` table. They are resolved at runtime, not
// mirrored as bundles.
const PLATFORM_SPECIFIERS = new Set([
  'react',
  'react/jsx-runtime',
  'react-dom',
  'react-dom/client',
  '@tanstack/react-virtual',
  'zod',
  '@deepseek-ai/cordis',
  '@deepseek-ai/dsh-client-store',
])

// AW supplies its own tiny module under this id (RemoteSnapshotStream used by
// dsh-client-ui-session-status). The real api-gateway plugin would provide a
// second `remote` service and conflict with aw.services.
const AW_SHIM_IDS = new Set(['@deepseek-ai/dsh-api-gateway'])

const registryCache = new Map()

async function fetchJson(url) {
  if (registryCache.has(url)) return registryCache.get(url)
  const promise = (async () => {
    let lastError
    for (let attempt = 0; attempt < 4; attempt += 1) {
      try {
        const response = await fetch(url, { signal: AbortSignal.timeout(45_000) })
        if (!response.ok) throw new Error(`HTTP ${response.status} for ${url}`)
        return await response.json()
      } catch (error) {
        lastError = error
        await new Promise((resolveDelay) => setTimeout(resolveDelay, 500 * (attempt + 1)))
      }
    }
    throw lastError
  })()
  registryCache.set(url, promise)
  return promise
}

async function fetchBuffer(url) {
  let lastError
  for (let attempt = 0; attempt < 4; attempt += 1) {
    try {
      const response = await fetch(url, { signal: AbortSignal.timeout(120_000) })
      if (!response.ok) throw new Error(`HTTP ${response.status} for ${url}`)
      return Buffer.from(await response.arrayBuffer())
    } catch (error) {
      lastError = error
      await new Promise((resolveDelay) => setTimeout(resolveDelay, 500 * (attempt + 1)))
    }
  }
  throw lastError
}

async function packageMetadata(name, version) {
  const meta = await fetchJson(`${REGISTRY}/${encodeURIComponent(name).replace('%40', '@')}`)
  const entry = meta.versions?.[version]
  if (entry === undefined) {
    throw new Error(`[vendor-dsh] ${name}@${version} is not published (available: ${Object.keys(meta.versions ?? {}).slice(-6).join(', ')})`)
  }
  return { meta, entry }
}

function sha512Base64(buffer) {
  return createHash('sha512').update(buffer).digest('base64')
}

function sha256(buffer) {
  return createHash('sha256').update(buffer).digest('hex')
}

function walk(dir) {
  const files = []
  for (const name of readdirSync(dir)) {
    const full = join(dir, name)
    if (statSync(full).isDirectory()) files.push(...walk(full))
    else files.push(full)
  }
  return files
}

// Deterministic record of the final vendored tree (pristine mirror + patches):
// relative path -> sha256 for every file under packages/ and web-shell/. No
// timestamps or absolute paths, so replaying the mirror on a temp directory
// reproduces the same INTEGRITY.json and scripts/check-vendor-integrity.mjs
// can compare any tree against the committed record offline.
export function writeIntegrityManifest(vendorDir = OUT) {
  const files = {}
  let totalBytes = 0
  for (const root of INTEGRITY_ROOTS) {
    const rootDir = join(vendorDir, root)
    if (!existsSync(rootDir)) {
      throw new Error(`[vendor-dsh] cannot record integrity: ${rootDir} does not exist`)
    }
    for (const file of walk(rootDir).sort()) {
      const rel = relative(vendorDir, file).replaceAll('\\', '/')
      const bytes = readFileSync(file)
      files[rel] = sha256(bytes)
      totalBytes += bytes.length
    }
  }
  const sorted = Object.fromEntries(Object.entries(files).sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0)))
  const manifest = {
    version: 1,
    algorithm: 'sha256',
    roots: [...INTEGRITY_ROOTS],
    fileCount: Object.keys(sorted).length,
    totalBytes,
    treeSha256: canonicalTreeSha256(sorted),
    files: sorted,
  }
  const manifestFile = join(vendorDir, INTEGRITY_FILE)
  writeFileSync(manifestFile, `${JSON.stringify(manifest, null, 2)}\n`)
  console.log(`[vendor-dsh] wrote ${manifestFile} (${manifest.fileCount} files, tree sha256 ${manifest.treeSha256})`)
  return manifest
}

function copyFilteredPackage(extractedRoot, targetDir) {
  rmSync(targetDir, { recursive: true, force: true })
  mkdirSync(targetDir, { recursive: true })
  const copyOne = (name) => {
    const source = join(extractedRoot, name)
    if (!existsSync(source)) return
    cpSync(source, join(targetDir, name), { recursive: true })
  }
  copyOne('package.json')
  copyOne('LICENSE')
  copyOne('LICENSE.md')
  copyOne('locale')
  const libSource = join(extractedRoot, 'lib')
  if (existsSync(libSource)) {
    for (const file of walk(libSource)) {
      if (file.endsWith('.map')) continue
      const rel = relative(libSource, file)
      const target = join(targetDir, 'lib', rel)
      mkdirSync(dirname(target), { recursive: true })
      cpSync(file, target)
    }
  }
}

function requireSpecifiers(clientPath) {
  if (!existsSync(clientPath)) return []
  const source = readFileSync(clientPath, 'utf8')
  const found = new Set()
  for (const match of source.matchAll(/require\((["'`])([^"'`]+)\1\)/g)) {
    const specifier = match[2]
    if (specifier.includes('${')) continue
    found.add(specifier)
  }
  return [...found]
}

function stripPackageSubpath(specifier) {
  return specifier.replace(/\/(client|browser|node)$/, '')
}

async function resolvePackageName(specifier) {
  if (specifier.startsWith('.') || specifier.startsWith('node:')) return undefined
  const candidates = [stripPackageSubpath(specifier), specifier]
  for (const candidate of candidates) {
    if (!candidate.startsWith('@deepseek-ai/')) continue
    if (PLATFORM_SPECIFIERS.has(candidate)) return undefined
    if (candidate === '@deepseek-ai/cordis') return undefined
    if (AW_SHIM_IDS.has(candidate)) return undefined
    const parts = candidate.split('/')
    if (parts.length !== 2) continue
    const meta = await fetchJson(`${REGISTRY}/${encodeURIComponent(candidate).replace('%40', '@')}`)
    if (meta.versions?.[VERSION] !== undefined) return candidate
  }
  return undefined
}

// Patch files carry repository-root-relative paths so they can be applied by
// hand from the repository root:
//   git apply src/apps/client/vendor/dsh/patches/<name>.patch
// For a custom --out, strip the vendor prefix so git apply (run with cwd set to
// the mirror directory) finds the same files under <out>/packages/.
function relativizePatchPaths(patch, name) {
  const prefix = PATCH_TARGET_PREFIX
  const lines = patch.split('\n').map((line) => {
    if (line.startsWith('diff --git ')) {
      const match = /^diff --git a\/(\S+) b\/(\S+)$/.exec(line)
      if (match === null || !match[1].startsWith(prefix) || !match[2].startsWith(prefix)) {
        throw new Error(`[vendor-dsh] patch ${name} has diff paths outside ${prefix}`)
      }
      return `diff --git a/${match[1].slice(prefix.length)} b/${match[2].slice(prefix.length)}`
    }
    if (line.startsWith('--- a/')) {
      if (!line.startsWith(`--- a/${prefix}`)) {
        throw new Error(`[vendor-dsh] patch ${name} has a source path outside ${prefix}`)
      }
      return `--- a/${line.slice(`--- a/${prefix}`.length)}`
    }
    if (line.startsWith('+++ b/')) {
      if (!line.startsWith(`+++ b/${prefix}`)) {
        throw new Error(`[vendor-dsh] patch ${name} has a target path outside ${prefix}`)
      }
      return `+++ b/${line.slice(`+++ b/${prefix}`.length)}`
    }
    return line
  })
  return lines.join('\n')
}

function applyVendorPatches(outDir) {
  if (!existsSync(PATCHES_DIR)) {
    throw new Error(`[vendor-dsh] patches directory not found: ${PATCHES_DIR}`)
  }
  const names = readdirSync(PATCHES_DIR)
    .filter((name) => name.endsWith('.patch'))
    .sort()
  if (names.length === 0) {
    console.warn(`[vendor-dsh] no patches found in ${PATCHES_DIR}`)
    return
  }
  const isDefaultOut = resolve(outDir) === DEFAULT_OUT
  const work = isDefaultOut ? null : mkdtempSync(join(tmpdir(), 'vendor-dsh-patches-'))
  try {
    for (const name of names) {
      const source = join(PATCHES_DIR, name)
      let patchFile = source
      if (!isDefaultOut) {
        patchFile = join(work, name)
        writeFileSync(patchFile, relativizePatchPaths(readFileSync(source, 'utf8'), name))
      }
      try {
        // For the committed mirror apply the original repository-root paths;
        // cwd is pinned to ROOT so the script works from any directory.
        execFileSync('git', ['apply', '--whitespace=nowarn', patchFile], {
          cwd: isDefaultOut ? ROOT : outDir,
          stdio: ['ignore', 'inherit', 'inherit'],
        })
      } catch (error) {
        throw new Error(
          `[vendor-dsh] patch ${name} did not apply; the vendor tree may be partially patched. ` +
          `Restore ${PATCH_TARGET_PREFIX}packages and re-run. ` +
          `${error instanceof Error ? error.message : String(error)}`,
        )
      }
      console.log(`[vendor-dsh] applied ${name}`)
    }
  } finally {
    if (work !== null) rmSync(work, { recursive: true, force: true })
  }
}

async function main() {
  if (INTEGRITY_ONLY) {
    for (const root of INTEGRITY_ROOTS) {
      if (!existsSync(join(OUT, root))) {
        throw new Error(`[vendor-dsh] --integrity-only: ${join(OUT, root)} does not exist; run a mirror first`)
      }
    }
    writeIntegrityManifest(OUT)
    return
  }
  if (PATCHES_ONLY) {
    if (!existsSync(PACKAGES_OUT)) {
      throw new Error(`[vendor-dsh] --patches-only: ${PACKAGES_OUT} does not exist; run a mirror first`)
    }
    console.log(`[vendor-dsh] applying patches to ${OUT}`)
    applyVendorPatches(OUT)
    writeIntegrityManifest(OUT)
    return
  }
  const work = mkdtempSync(join(tmpdir(), 'vendor-dsh-'))
  console.log(`[vendor-dsh] mirroring DSH ${VERSION} from ${REGISTRY} into ${OUT}`)
  const packages = new Map() // name -> {meta, entry, tarball, sha512, extractedRoot}
  const queue = [...ROOT_PACKAGES]
  const discovered = new Set(ROOT_PACKAGES)

  while (queue.length > 0) {
    const batch = queue.splice(0, 4)
    await Promise.all(batch.map(async (name) => {
      if (packages.has(name)) return
      const { entry } = await packageMetadata(name, VERSION)
      const tarballUrl = entry.dist.tarball
      const integrity = entry.dist.integrity
      if (typeof integrity !== 'string' || !integrity.startsWith('sha512-')) {
        throw new Error(`[vendor-dsh] ${name}@${VERSION} has no sha512 integrity`)
      }
      const expected = integrity.slice('sha512-'.length)
      const buffer = await fetchBuffer(tarballUrl)
      const actual = sha512Base64(buffer)
      if (actual !== expected) throw new Error(`[vendor-dsh] ${name}@${VERSION} sha512 mismatch`)
      const short = name.split('/').pop()
      const dir = join(work, short)
      mkdirSync(dir, { recursive: true })
      const tgz = join(dir, 'package.tgz')
      writeFileSync(tgz, buffer)
      const extracted = join(dir, 'extracted')
      mkdirSync(extracted, { recursive: true })
      execFileSync('tar', ['-xzf', tgz, '-C', extracted])
      const root = join(extracted, 'package')
      packages.set(name, {
        name,
        entry,
        tarballUrl,
        sha512: actual,
        unpackedSize: entry.dist.unpackedSize,
        root,
        short,
      })
      const clientPath = join(root, 'lib', 'client.js')
      for (const specifier of requireSpecifiers(clientPath)) {
        const dep = await resolvePackageName(specifier)
        if (dep === undefined || discovered.has(dep)) continue
        discovered.add(dep)
        queue.push(dep)
      }
    }))
  }

  rmSync(PACKAGES_OUT, { recursive: true, force: true })
  mkdirSync(PACKAGES_OUT, { recursive: true })

  const rows = []
  const descriptions = new Map()
  for (const name of [...packages.keys()].sort()) {
    const pkg = packages.get(name)
    const pkgJson = JSON.parse(readFileSync(join(pkg.root, 'package.json'), 'utf8'))
    const target = join(PACKAGES_OUT, pkg.short)
    copyFilteredPackage(pkg.root, target)
    const mirroredFiles = walk(target)
    const mirroredSize = mirroredFiles.reduce((sum, file) => sum + statSync(file).size, 0)
    const clientPath = join(pkg.root, 'lib', 'client.js')
    if (!existsSync(clientPath)) throw new Error(`[vendor-dsh] ${name}@${VERSION} has no lib/client.js`)
    const row = {
      name,
      version: VERSION,
      license: pkgJson.license ?? 'MIT',
      registry: REGISTRY,
      tarball: pkg.tarballUrl,
      tarballSha512: pkg.sha512,
      unpackedSize: pkg.unpackedSize,
      mirroredSize,
      mirrorPath: `src/apps/client/vendor/dsh/packages/${pkg.short}`,
      clientEntry: 'lib/client.js',
      role: 'runtime',
      purpose: descriptions.get(name) ?? (pkgJson.description ?? name),
    }
    rows.push(row)
  }

  // Built web shell: the Vite bundle served by @deepseek-ai/dsh-web-frontend.
  // Its `dist/assets` holds one entry script, one stylesheet, and fonts; the
  // shell bundle statically links Cordis/zod/client-store and seeds no React.
  const shellMeta = await packageMetadata('@deepseek-ai/dsh-web-frontend', VERSION)
  const shellTarball = shellMeta.entry.dist.tarball
  const shellBuffer = await fetchBuffer(shellTarball)
  const shellSha = sha512Base64(shellBuffer)
  const expectedShell = shellMeta.entry.dist.integrity?.slice('sha512-'.length)
  if (expectedShell !== undefined && shellSha !== expectedShell) {
    throw new Error('[vendor-dsh] dsh-web-frontend sha512 mismatch')
  }
  const shellWork = join(work, 'web-frontend')
  mkdirSync(shellWork, { recursive: true })
  writeFileSync(join(shellWork, 'package.tgz'), shellBuffer)
  const shellExtracted = join(shellWork, 'extracted')
  mkdirSync(shellExtracted, { recursive: true })
  execFileSync('tar', ['-xzf', join(shellWork, 'package.tgz'), '-C', shellExtracted])
  const shellRoot = join(shellExtracted, 'package')
  const assetsRoot = join(shellRoot, 'dist', 'assets')
  const shellFiles = walk(assetsRoot).filter((file) => !file.endsWith('.map'))
  rmSync(SHELL_OUT, { recursive: true, force: true })
  mkdirSync(SHELL_OUT, { recursive: true })
  const builtFiles = []
  for (const file of shellFiles) {
    const rel = relative(assetsRoot, file)
    const target = join(SHELL_OUT, rel)
    mkdirSync(dirname(target), { recursive: true })
    cpSync(file, target)
    const bytes = readFileSync(target)
    builtFiles.push({ file: rel, bytes: bytes.length, sha256: sha256(bytes) })
  }
  const licensePath = join(shellRoot, 'LICENSE')
  if (existsSync(licensePath)) cpSync(licensePath, join(SHELL_OUT, 'LICENSE'))

  const shellEntry = builtFiles.find((row) => /^index-.*\.js$/.test(row.file))
  const shellCss = builtFiles.filter((row) => row.file.endsWith('.css'))
  if (shellEntry === undefined || shellCss.length === 0) {
    throw new Error('[vendor-dsh] web-frontend dist/assets has no index-*.js or *.css')
  }

  const packagesBytes = rows.reduce((sum, row) => sum + row.mirroredSize, 0)
  const webShellBytes = walk(SHELL_OUT).reduce((sum, file) => sum + statSync(file).size, 0)

  const versions = {
    release: VERSION,
    registry: REGISTRY,
    capturedAt: new Date().toISOString(),
    expandedAt: new Date().toISOString().slice(0, 10),
    packages: rows,
    builtArtifacts: [
      {
        name: 'dsh-web-shell (built client assets from @deepseek-ai/dsh-web-frontend)',
        version: VERSION,
        license: shellMeta.entry.license ?? 'MIT',
        upstream: `npm @deepseek-ai/dsh-web-frontend@${VERSION} dist/assets`,
        mirrorPath: 'src/apps/client/vendor/dsh/web-shell',
        files: builtFiles,
        note: 'Single Vite ESM shell bundle, shell CSS and fonts. The shell statically links Cordis, zod and @deepseek-ai/dsh-client-store; React, TanStack Virtual, slots, primitives and dockkit are client graph rows under packages/.',
      },
    ],
    stockGraph: {
      entries: ROOT_PACKAGES,
      awShimEntries: [...AW_SHIM_IDS],
      platformModules: [...PLATFORM_SPECIFIERS].sort(),
      note: 'Root graph rows loaded by src/apps/client/build.mjs. Transitive packages were mirrored from each client bundle require() closure. @deepseek-ai/dsh-api-gateway is an AW-built shim (RemoteSnapshotStream only) because the real package would provide a second remote service.',
    },
    totals: {
      packageCount: rows.length,
      packagesBytes,
      webShellBytes,
      vendorBytes: packagesBytes + webShellBytes,
    },
  }
  writeFileSync(join(OUT, 'VERSIONS.json'), `${JSON.stringify(versions, null, 2)}\n`)
  console.log(`[vendor-dsh] mirrored ${rows.length} packages (${(packagesBytes / 1024 / 1024).toFixed(1)} MiB) and shell ${shellEntry.file} (${(webShellBytes / 1024 / 1024).toFixed(1)} MiB)`)
  console.log(`[vendor-dsh] wrote ${join(OUT, 'VERSIONS.json')}`)
  applyVendorPatches(OUT)
  writeIntegrityManifest(OUT)
  rmSync(work, { recursive: true, force: true })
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
  main().catch((error) => {
    console.error(error)
    process.exit(1)
  })
}
