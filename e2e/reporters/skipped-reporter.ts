import { readdirSync, statSync, unlinkSync } from "node:fs";
import { join, relative } from "node:path";
import type { FullResult, Reporter, TestCase, TestResult } from "@playwright/test/reporter";

const MAX_TRACES = 5;

function walk(dir: string): string[] {
  let entries: string[] = [];
  try {
    for (const entry of readdirSync(dir, { withFileTypes: true })) {
      const path = join(dir, entry.name);
      if (entry.isDirectory()) entries = entries.concat(walk(path));
      else entries.push(path);
    }
  } catch {
    // no test-results directory: nothing to cap
  }
  return entries;
}

/**
 * Fails the run if any test is skipped, and caps retained traces at five.
 * V1 rule: skipped=0. A skipped test is a dishonest green, not a neutral
 * outcome, so this reporter turns it into a non-zero exit.
 */
export default class SkippedReporter implements Reporter {
  private skipped: string[] = [];
  private retried: string[] = [];

  onTestEnd(test: TestCase, result: TestResult): void {
    if (result.status === "skipped") this.skipped.push(test.titlePath().join(" > "));
    if (result.retry > 0) this.retried.push(`${test.titlePath().join(" > ")} retry=${result.retry}`);
  }

  onEnd(_result: FullResult): void {
    const dir = join(process.cwd(), "test-results");
    const traces = walk(dir)
      .filter((file) => file.endsWith("trace.zip"))
      .map((file) => ({ file, mtime: statSync(file).mtimeMs }))
      .sort((a, b) => a.mtime - b.mtime);
    for (const trace of traces.slice(0, Math.max(0, traces.length - MAX_TRACES))) {
      try {
        unlinkSync(trace.file);
        console.log(`[skipped-reporter] trace cap: removed ${relative(process.cwd(), trace.file)}`);
      } catch {
        // best effort
      }
    }

    if (this.retried.length > 0) {
      console.error(`\nRETRIES>0: retries are disabled for V1 evidence; saw ${this.retried.length}:`);
      for (const line of this.retried) console.error(`  - ${line}`);
      process.exitCode = 1;
    }
    if (this.skipped.length > 0) {
      console.error(`\nSKIPPED>0: ${this.skipped.length} skipped test(s) — skipped=0 is a hard V1 rule.`);
      for (const line of this.skipped) console.error(`  - ${line}`);
      console.error("A skipped test must be deleted or fixed, never reported as green.\n");
      process.exitCode = 1;
    }
  }
}
