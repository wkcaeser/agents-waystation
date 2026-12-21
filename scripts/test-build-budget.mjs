#!/usr/bin/env node
// Unit checks for the client first-screen gzip budget gate exported by
// src/apps/client/build.mjs. Pure logic: no client build, no browser, no
// network. `make check` runs this so the gate cannot silently regress.
import assert from 'node:assert/strict'
import { FIRST_SCREEN_BUDGET_BYTES, evaluateFirstScreenBudget } from '../src/apps/client/build.mjs'

let count = 0
function check(name, fn) {
  fn()
  count += 1
  console.log(`ok ${count} - ${name}`)
}

check('accepts a production first screen within the budget', () => {
  const result = evaluateFirstScreenBudget({ firstScreenGzip: FIRST_SCREEN_BUDGET_BYTES - 1, mode: 'production' })
  assert.equal(result.ok, true)
  assert.equal(result.failed, false)
  assert.equal(result.overBudget, false)
  assert.equal(result.enforced, true)
  assert.equal(result.overrunAllowed, false)
  assert.equal(result.message, '')
  assert.equal(result.budget, FIRST_SCREEN_BUDGET_BYTES)
})

check('accepts a production first screen exactly at the budget', () => {
  const result = evaluateFirstScreenBudget({ firstScreenGzip: FIRST_SCREEN_BUDGET_BYTES, mode: 'production' })
  assert.equal(result.ok, true)
  assert.equal(result.overBudget, false)
})

check('fails a production build over the budget with a clear override hint', () => {
  const result = evaluateFirstScreenBudget({ firstScreenGzip: FIRST_SCREEN_BUDGET_BYTES + 12_345, mode: 'production' })
  assert.equal(result.ok, false)
  assert.equal(result.failed, true)
  assert.equal(result.overBudget, true)
  assert.equal(result.overBy, 12_345)
  assert.equal(result.overrunAllowed, false)
  assert.match(result.message, /first-screen gzip 2012345 bytes exceeds the 2000000 byte budget by 12345 bytes/)
  assert.match(result.message, /--allow-budget-overrun/)
})

check('explicit --allow-budget-overrun accepts an intentional overrun with a warning', () => {
  const result = evaluateFirstScreenBudget({
    firstScreenGzip: FIRST_SCREEN_BUDGET_BYTES + 1,
    mode: 'production',
    allowOverrun: true,
  })
  assert.equal(result.ok, true)
  assert.equal(result.failed, false)
  assert.equal(result.overrunAllowed, true)
  assert.match(result.message, /continuing because --allow-budget-overrun was passed/)
})

check('dev builds report an overrun but never fail', () => {
  const result = evaluateFirstScreenBudget({ firstScreenGzip: FIRST_SCREEN_BUDGET_BYTES * 2, mode: 'dev' })
  assert.equal(result.ok, true)
  assert.equal(result.failed, false)
  assert.equal(result.enforced, false)
  assert.equal(result.overrunAllowed, false)
  assert.match(result.message, /--dev builds report the overrun but do not enforce the budget/)
})

check('honours an explicit budget override', () => {
  const ok = evaluateFirstScreenBudget({ firstScreenGzip: 500, budget: 1000, mode: 'production' })
  assert.equal(ok.ok, true)
  const failed = evaluateFirstScreenBudget({ firstScreenGzip: 1001, budget: 1000, mode: 'production' })
  assert.equal(failed.ok, false)
  assert.equal(failed.overBy, 1)
})

check('rejects invalid inputs', () => {
  assert.throws(() => evaluateFirstScreenBudget({ firstScreenGzip: -1 }), TypeError)
  assert.throws(() => evaluateFirstScreenBudget({ firstScreenGzip: Number.NaN }), TypeError)
  assert.throws(() => evaluateFirstScreenBudget({ firstScreenGzip: 10, budget: 0 }), TypeError)
})

console.log(`OK: ${count} first-screen budget gate checks passed`)
