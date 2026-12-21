import { afterEach, describe, expect, it } from 'vitest'
import {
  activatePickerHistoryGuard,
  armPickerHistoryRewind,
  clearPickerHistoryRewind,
  isPickerHistoryNavigationGuarded,
  resetPickerHistoryGuardForTests,
} from './picker-history'

afterEach(() => {
  resetPickerHistoryGuardForTests()
})

describe('picker history navigation guard', () => {
  it('ignores popstate while a picker history entry is active', () => {
    expect(isPickerHistoryNavigationGuarded(1000)).toBe(false)
    const release = activatePickerHistoryGuard()
    expect(isPickerHistoryNavigationGuarded(1000)).toBe(true)
    release()
    expect(isPickerHistoryNavigationGuarded(1000)).toBe(false)
    // Releasing twice must not decrement another owner.
    release()
    const second = activatePickerHistoryGuard()
    release()
    expect(isPickerHistoryNavigationGuarded(1000)).toBe(true)
    second()
    expect(isPickerHistoryNavigationGuarded(1000)).toBe(false)
  })

  it('guards the short history rewind window only', () => {
    armPickerHistoryRewind(10_000)
    expect(isPickerHistoryNavigationGuarded(10_001)).toBe(true)
    expect(isPickerHistoryNavigationGuarded(11_499)).toBe(true)
    expect(isPickerHistoryNavigationGuarded(11_500)).toBe(false)
    armPickerHistoryRewind(20_000)
    clearPickerHistoryRewind()
    expect(isPickerHistoryNavigationGuarded(20_001)).toBe(false)
  })
})
