#!/usr/bin/env node
// Boot audit for a built Waystation Web client dist.
//
// Serves `--dist` and a minimal mock AW REST API on one local origin, opens
// `/?bootAudit=1` with Playwright Chromium, and reports Cordis entry states,
// `__AW_BOOT_ERRORS__`, fatal panel state, mounted slots, screenshot and text.
//
// Usage:
//   node scripts/aw-boot-audit.mjs [--dist src/apps/client/dist] [--port 18111]
//     [--out /tmp/aw-boot-audit] [--timeout 12000] [--viewport 1440x900]
//
// The mock does not implement the WTP v2 WebSocket (`/api/v1/realtime`), so the
// expected `v2/connect` socket-close error is separated from real boot errors.
// Chromium normally runs with the host libraries; if a sandbox needs them:
//   LD_LIBRARY_PATH=/host/usr/lib/x86_64-linux-gnu:/host/lib/x86_64-linux-gnu \
//     node scripts/aw-boot-audit.mjs --dist src/apps/client/dist
import http from "node:http";
import { mkdirSync, readFileSync, statSync, writeFileSync, existsSync } from "node:fs";
import { tmpdir } from "node:os";
import { extname, join, resolve, sep } from "node:path";
import { chromium } from "@playwright/test";

const ROOT = resolve(import.meta.dirname, "..");
const argv = process.argv.slice(2);
function arg(flag, fallback) {
  const index = argv.indexOf(flag);
  if (index === -1) return fallback;
  const value = argv[index + 1];
  if (value === undefined || value.startsWith("--")) {
    throw new Error(`${flag} requires a value`);
  }
  return value;
}
function flag(name) {
  return argv.includes(name);
}
if (flag("--help") || flag("-h")) {
  console.log("usage: node scripts/aw-boot-audit.mjs [--dist <dir>] [--port <port>] [--out <dir>] [--timeout <ms>] [--viewport <w>x<h>]");
  process.exit(0);
}

const distArg = arg("--dist", undefined);
const DIST = distArg === undefined ? join(ROOT, "src/apps/client/dist") : resolve(process.cwd(), distArg);
const PORT = Number(arg("--port", "18111"));
const OUT = resolve(process.cwd(), arg("--out", join(tmpdir(), "aw-boot-audit")));
const WAIT_MS = Number(arg("--timeout", "12000"));
const [VIEW_W, VIEW_H] = arg("--viewport", "1440x900").split("x").map(Number);
if (!existsSync(join(DIST, "index.html"))) {
  console.error(`aw-boot-audit: ${DIST}/index.html not found; build the client first or pass --dist`);
  process.exit(2);
}

const MIME = {
  ".html": "text/html; charset=utf-8",
  ".js": "application/javascript; charset=utf-8",
  ".mjs": "application/javascript; charset=utf-8",
  ".css": "text/css; charset=utf-8",
  ".json": "application/json; charset=utf-8",
  ".svg": "image/svg+xml",
  ".png": "image/png",
  ".jpg": "image/jpeg",
  ".ico": "image/x-icon",
  ".woff": "font/woff",
  ".woff2": "font/woff2",
  ".ttf": "font/ttf",
  ".wasm": "application/wasm",
  ".map": "application/json; charset=utf-8",
  ".txt": "text/plain; charset=utf-8",
};

const user = {
  id: "audit-user",
  email: "audit@example.com",
  displayName: "Audit Tester",
  locale: "en",
  emailVerified: true,
};
const hosts = [
  {
    id: "audit-host",
    name: "Audit Host",
    online: true,
    harnesses: [
      {
        id: "dsh",
        kind: "dsh",
        displayName: "DeepSeek Harness",
        enabled: true,
        capabilities: ["steer", "queue", "approval"],
      },
    ],
  },
];
const sessions = [
  {
    id: "audit-session",
    title: "Audit session",
    cwd: "/tmp",
    hostId: "audit-host",
    harnessId: "dsh",
    harnessKind: "dsh",
    latestSeq: 3,
    lastReadSeq: 3,
    runtime: { state: "idle" },
    updatedAt: new Date().toISOString(),
    capabilities: ["steer", "queue"],
  },
];

const failedResponses = [];
let realtimeAttempts = 0;

function json(res, body, status = 200) {
  res.statusCode = status;
  res.setHeader("content-type", "application/json; charset=utf-8");
  res.setHeader("cache-control", "no-store");
  res.end(JSON.stringify(body));
}

function serveApi(req, res, pathname) {
  if (pathname === "/api/v1/auth/me") {
    if (req.method === "PATCH") {
      let body = "";
      req.on("data", (chunk) => (body += chunk));
      req.on("end", () => {
        try {
          const parsed = JSON.parse(body || "{}");
          if (parsed.locale === "zh" || parsed.locale === "en") user.locale = parsed.locale;
        } catch {
          // Keep the default locale for an unreadable mock request.
        }
        json(res, { user });
      });
      return;
    }
    json(res, { user });
    return;
  }
  if (pathname === "/api/v1/hosts") {
    json(res, { hosts });
    return;
  }
  if (pathname === "/api/v1/sessions") {
    json(res, { sessions });
    return;
  }
  if (pathname.startsWith("/api/v1/sessions/audit-session")) {
    if (pathname.endsWith("/files")) {
      json(res, { files: [] });
      return;
    }
    if (pathname.includes("/events")) {
      json(res, { events: [], hasOlder: false, coverage: null });
      return;
    }
  }
  json(res, { ok: true, value: {} });
}

function serveStatic(req, res, pathname) {
  let rel = decodeURIComponent(pathname).replace(/^\/+/, "");
  if (rel === "") rel = "index.html";
  let full = resolve(DIST, rel);
  if (full !== DIST && !full.startsWith(DIST + sep)) {
    res.statusCode = 403;
    res.end("forbidden");
    return;
  }
  let exists = false;
  try {
    exists = statSync(full).isFile();
  } catch {
    exists = false;
  }
  if (!exists) {
    if (extname(rel) !== "") {
      res.statusCode = 404;
      res.setHeader("content-type", "text/plain; charset=utf-8");
      res.end("not found");
      return;
    }
    full = join(DIST, "index.html");
  }
  const data = readFileSync(full);
  res.statusCode = 200;
  res.setHeader("content-type", MIME[extname(full).toLowerCase()] ?? "application/octet-stream");
  res.setHeader("cache-control", "no-store");
  res.end(data);
}

const server = http.createServer((req, res) => {
  let pathname;
  try {
    pathname = decodeURIComponent(new URL(req.url ?? "/", "http://localhost").pathname);
  } catch {
    res.statusCode = 400;
    res.end("bad request");
    return;
  }
  res.on("finish", () => {
    if (res.statusCode >= 400) failedResponses.push({ method: req.method, path: pathname, status: res.statusCode });
  });
  if (pathname.startsWith("/api/")) {
    serveApi(req, res, pathname);
    return;
  }
  serveStatic(req, res, pathname);
});
server.on("upgrade", (req, socket) => {
  const pathname = new URL(req.url ?? "/", "http://localhost").pathname;
  if (pathname.startsWith("/api/")) realtimeAttempts += 1;
  socket.destroy();
});

function stateName(state) {
  return ["pending", "loading", "active", "failed", "disposed", "unloading"][state] ?? `state-${String(state)}`;
}

const report = {
  dist: DIST,
  url: "",
  timeoutMs: WAIT_MS,
  fatal: null,
  bootReady: null,
  entries: [],
  entriesSummary: { total: 0, active: 0, pending: 0, failed: 0, other: 0 },
  nonActive: [],
  bootErrors: [],
  knownNetworkErrors: [],
  unexpectedBootErrors: [],
  bootApplied: [],
  bootLoaded: [],
  realtimeAttempts: 0,
  failedResponses: [],
  pageErrors: [],
  consoleErrors: [],
  slots: [],
  markers: {},
  rootTextPreview: "",
  screenshot: "",
  textFile: "",
  ok: false,
};

let browser;
try {
  await new Promise((resolveListen, rejectListen) => {
    server.once("error", rejectListen);
    server.listen(PORT, "127.0.0.1", resolveListen);
  });
  const address = server.address();
  const actualPort = typeof address === "object" && address !== null ? address.port : PORT;
  report.url = `http://127.0.0.1:${actualPort}/?bootAudit=1`;
  mkdirSync(OUT, { recursive: true });

  browser = await chromium.launch({ headless: true });
  const page = await browser.newPage({ viewport: { width: VIEW_W, height: VIEW_H } });
  page.on("pageerror", (error) => report.pageErrors.push(String(error).slice(0, 1000)));
  page.on("console", (message) => {
    if (message.type() === "error") report.consoleErrors.push(message.text().slice(0, 1000));
  });

  await page.goto(report.url, { waitUntil: "domcontentloaded", timeout: 60_000 });
  const deadline = Date.now() + WAIT_MS;
  while (Date.now() < deadline) {
    const settled = await page
      .evaluate(() => {
        const fatal = document.getElementById("aw-fatal");
        if (fatal !== null && fatal.hidden === false) return true;
        if (window.__AW_BOOT_READY__ !== true) return false;
        const ctx = window.__AW_CTX__;
        if (ctx === undefined) return true;
        const entries = [...ctx.loader.entries()];
        return entries.length > 0 && entries.every((entry) => entry.fiber?.state >= 2);
      })
      .catch(() => false);
    if (settled) break;
    await page.waitForTimeout(250);
  }
  // Let async plugin effects and rejected promises record into boot errors.
  await page.waitForTimeout(800);

  const observed = await page.evaluate(() => {
    const ctx = window.__AW_CTX__;
    const stateNames = ["pending", "loading", "active", "failed", "disposed", "unloading"];
    const entries = ctx === undefined
      ? []
      : [...ctx.loader.entries()].map((entry) => ({
          id: entry.options?.name ?? entry.options?.id ?? "unknown",
          state: stateNames[entry.fiber?.state] ?? (entry.fiber?.state === undefined ? "no-fiber" : `state-${entry.fiber.state}`),
        }));
    const fatalPanel = document.getElementById("aw-fatal");
    const root = document.getElementById("root");
    return {
      fatal: fatalPanel !== null && fatalPanel.hidden === false ? fatalPanel.innerText.slice(0, 3000) : null,
      bootReady: window.__AW_BOOT_READY__ === true,
      entries,
      bootErrors: Array.isArray(window.__AW_BOOT_ERRORS__) ? window.__AW_BOOT_ERRORS__ : [],
      bootApplied: Array.isArray(window.__AW_BOOT_APPLIED__) ? window.__AW_BOOT_APPLIED__ : [],
      bootLoaded: Array.isArray(window.__AW_BOOT_LOADED__) ? window.__AW_BOOT_LOADED__.map((item) => item.id ?? item) : [],
      hasCtx: ctx !== undefined,
      slots: [...new Set([...document.querySelectorAll("[data-slot]")].map((element) => element.getAttribute("data-slot")))].sort(),
      markers: {
        hasConversationSlot: document.querySelector('[data-slot="main.conversation"]') !== null,
        hasComposerInput: document.querySelector("[data-composer-input]") !== null,
        hasSessionTree: document.querySelector('[role="tree"]') !== null,
        hasApprovalCard: document.querySelector("[data-approval-key]") !== null,
      },
      rootText: (root?.innerText ?? "").slice(0, 4000),
    };
  });

  Object.assign(report, {
    fatal: observed.fatal,
    bootReady: observed.bootReady,
    entries: observed.entries,
    bootErrors: observed.bootErrors,
    bootApplied: observed.bootApplied,
    bootLoaded: observed.bootLoaded,
    slots: observed.slots,
    markers: observed.markers,
    rootTextPreview: observed.rootText.slice(0, 2000),
    hasBootAuditCtx: observed.hasCtx,
  });
  const summary = { total: report.entries.length, active: 0, pending: 0, failed: 0, other: 0 };
  for (const entry of report.entries) {
    if (entry.state === "active") summary.active += 1;
    else if (entry.state === "pending" || entry.state === "loading") summary.pending += 1;
    else if (entry.state === "failed") summary.failed += 1;
    else summary.other += 1;
  }
  report.entriesSummary = summary;
  report.nonActive = report.entries.filter((entry) => entry.state !== "active");
  // The mock intentionally has no WTP v2 WebSocket. Its socket-close error is
  // recorded by aw-services as `v2/connect`; separate it from real failures.
  for (const item of report.bootErrors) {
    if (item && item.scope === "v2/connect") report.knownNetworkErrors.push(item);
    else report.unexpectedBootErrors.push(item);
  }
  report.realtimeAttempts = realtimeAttempts;
  report.failedResponses = failedResponses;
  report.screenshot = join(OUT, "boot.png");
  report.textFile = join(OUT, "root.txt");
  await page.screenshot({ path: report.screenshot, fullPage: true });
  writeFileSync(report.textFile, `${observed.rootText}\n`);
  report.ok =
    report.fatal === null &&
    report.bootReady === true &&
    report.entries.length > 0 &&
    report.nonActive.length === 0 &&
    report.unexpectedBootErrors.length === 0 &&
    report.failedResponses.length === 0 &&
    report.pageErrors.length === 0;
} finally {
  await browser?.close().catch(() => undefined);
  await new Promise((resolveClose) => server.close(resolveClose));
}

mkdirSync(OUT, { recursive: true });
const reportFile = join(OUT, "report.json");
writeFileSync(reportFile, `${JSON.stringify(report, null, 2)}\n`);
console.log(JSON.stringify(report, null, 2));
if (!report.ok) process.exitCode = 1;
