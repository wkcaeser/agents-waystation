import { join } from "node:path";

/**
 * Shared constants for the v2 Playwright suite.
 *
 * The suite talks to the isolated integration test stack only (server 18082 /
 * mock 18090 / DSH 3082). It never starts or stops that stack;
 * scripts/e2e-stack.sh owns it.
 */
export const BASE_URL = process.env.E2E_BASE_URL ?? "http://127.0.0.1:18082";
const RUNTIME_DIR = process.env.E2E_RUNTIME_DIR ?? "/tmp/waystation-e2e";
export const ACCOUNT_PATH = process.env.AW_ACCOUNT ?? join(RUNTIME_DIR, "state/account.json");
export const SERVER_LOG = process.env.E2E_SERVER_LOG ?? join(RUNTIME_DIR, "logs/server.log");
export const STORAGE_STATE = join(process.cwd(), "e2e", ".auth", "storage-state.json");
export const ARTIFACT_DIR = join(process.cwd(), "e2e", "artifacts", "v2");

/** Seeded by scripts/seed-v2-events.mjs (fixed ids, re-runnable). */
export const SEED = {
  longSessionId: "e2e-v2-long-history-0001",
  shortSessionId: "e2e-v2-short-history-0001",
  oneTurnSessionId: "e2e-v2-one-turn-0001",
  emptySessionId: "e2e-v2-empty-0001",
  longTurns: 1667,
  shortTurns: 3,
} as const;

/** First paint probe: number of session opens and the first-paint budget. */
export const PERF = { loads: 20, budgetMs: 500 } as const;

export function seededPrompt(turn: number): string {
  return `E2E-LONG prompt turn ${turn}`;
}

export function seededAnswer(turn: number): string {
  return `E2E-LONG answer turn ${turn}`;
}

/** Session list rows seen by the REST catalog (page uses the cookie session). */
export interface SessionRow {
  id: string;
  title: string;
  harnessKind: string;
  cwd: string;
}

export function percentile(samples: readonly number[], p: number): number {
  if (samples.length === 0) return Number.NaN;
  const sorted = [...samples].sort((a, b) => a - b);
  const index = Math.min(sorted.length - 1, Math.ceil((p / 100) * sorted.length) - 1);
  return sorted[index]!;
}
