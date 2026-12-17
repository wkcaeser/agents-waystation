import { execFileSync } from "node:child_process";

/**
 * After the browser suite, audit the v2 event log that the run produced.
 *
 * This turns every `make e2e` run into a durability/order check: a pass that
 * leaves a turn closed before its settlement, a seq gap or a duplicate rpc id
 * fails the suite instead of only showing up in a later manual audit.
 */
export default async function globalTeardown(): Promise<void> {
  try {
    const output = execFileSync(process.execPath, ["scripts/audit-session-events.mjs", "--db", "waystation_v1"], {
      cwd: process.cwd(),
      encoding: "utf8",
      timeout: 120_000,
    });
    const tail = output.trim().split("\n").slice(-2).join(" | ");
    console.log(`[global-teardown] event audit OK: ${tail}`);
  } catch (error) {
    const typed = error as { stdout?: string; stderr?: string; message?: string };
    console.error(`[global-teardown] event audit FAILED\n${typed.stdout ?? ""}${typed.stderr ?? ""}`);
    throw new Error(`v2 event-log audit failed: ${typed.message ?? "unknown error"}`);
  }
}
