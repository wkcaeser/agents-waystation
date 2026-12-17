#!/usr/bin/env node
// Independent result audit: skipped=0, retries=0, and an explicit per-test list.
// Run by scripts/e2e-run.sh after Playwright; exits non-zero on any violation
// even if Playwright's own exit code were 0.
import { readFileSync } from "node:fs";

const path = process.argv[2] ?? "test-results/results.json";
const results = JSON.parse(readFileSync(path, "utf8"));
const stats = results.stats ?? {};
const failures = [];
const skipped = [];
let tests = 0;

function visit(suite) {
  for (const spec of suite.specs ?? []) {
    for (const test of spec.tests ?? []) {
      tests += 1;
      for (const result of test.results ?? []) {
        if (result.status === "skipped") skipped.push(`${spec.title} [${spec.file}]`);
        if ((result.retry ?? 0) > 0) failures.push(`retry=${result.retry} ${spec.title}`);
      }
    }
  }
  for (const child of suite.suites ?? []) visit(child);
}
for (const suite of results.suites ?? []) visit(suite);

if (stats.skipped > 0) failures.push(`stats.skipped=${stats.skipped}`);
if (skipped.length > 0) failures.push(`${skipped.length} skipped test(s): ${skipped.join(" | ")}`);
if ((stats.flaky ?? 0) > 0) failures.push(`stats.flaky=${stats.flaky} (retries must be 0)`);
const expected = stats.expected ?? 0;
const unexpected = stats.unexpected ?? 0;
console.log(
  JSON.stringify(
    { tests, expected, unexpected, skipped: stats.skipped ?? 0, flaky: stats.flaky ?? 0, durationMs: stats.duration },
    null,
    2,
  ),
);
if (failures.length > 0) {
  console.error(`RESULT-AUDIT: FAIL\n- ${failures.join("\n- ")}`);
  process.exit(1);
}
if (expected === 0) {
  console.error("RESULT-AUDIT: FAIL — zero passing tests (empty or filtered run is not evidence)");
  process.exit(1);
}
console.log("RESULT-AUDIT: PASS (skipped=0, retries=0)");
