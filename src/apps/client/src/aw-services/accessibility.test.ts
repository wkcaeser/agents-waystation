import { describe, expect, it, vi } from 'vitest'
import { activationKeyIntent, focusTrapIndex, isActivationKey } from './accessibility'

describe('accessibility: activation keys', () => {
  it('recognizes Enter and Space activation keys only', () => {
    expect(isActivationKey('Enter')).toBe(true)
    expect(isActivationKey(' ')).toBe(true)
    expect(isActivationKey('Spacebar')).toBe(true)
    expect(isActivationKey('Tab')).toBe(false)
    expect(isActivationKey('Escape')).toBe(false)
    expect(isActivationKey('a')).toBe(false)
  })

  it('runs the action intent on Enter/Space, prevents default and ignores key repeat', () => {
    const preventDefault = vi.fn()
    expect(activationKeyIntent({ key: 'Enter', preventDefault })).toBe(true)
    expect(preventDefault).toHaveBeenCalledTimes(1)
    const preventDefaultSpace = vi.fn()
    expect(activationKeyIntent({ key: ' ', preventDefault: preventDefaultSpace })).toBe(true)
    expect(preventDefaultSpace).toHaveBeenCalledTimes(1)
    const preventDefaultRepeat = vi.fn()
    expect(activationKeyIntent({ key: 'Enter', repeat: true, preventDefault: preventDefaultRepeat })).toBe(false)
    expect(preventDefaultRepeat).not.toHaveBeenCalled()
    const preventDefaultOther = vi.fn()
    expect(activationKeyIntent({ key: 'a', preventDefault: preventDefaultOther })).toBe(false)
    expect(preventDefaultOther).not.toHaveBeenCalled()
  })
})

describe('accessibility: focus trap', () => {
  it('wraps forward and backward through focusable items', () => {
    expect(focusTrapIndex(0, 3, false)).toBe(1)
    expect(focusTrapIndex(1, 3, false)).toBe(2)
    expect(focusTrapIndex(2, 3, false)).toBe(0)
    expect(focusTrapIndex(0, 3, true)).toBe(2)
    expect(focusTrapIndex(2, 3, true)).toBe(1)
  })

  it('enters the list at the right end when focus is outside it', () => {
    expect(focusTrapIndex(-1, 3, false)).toBe(0)
    expect(focusTrapIndex(-1, 3, true)).toBe(2)
    expect(focusTrapIndex(9, 3, false)).toBe(0)
    expect(focusTrapIndex(9, 3, true)).toBe(2)
    expect(focusTrapIndex(0, 0, false)).toBe(-1)
    expect(focusTrapIndex(0, 0, true)).toBe(-1)
  })

  it('handles a single focusable item', () => {
    expect(focusTrapIndex(0, 1, false)).toBe(0)
    expect(focusTrapIndex(0, 1, true)).toBe(0)
  })
})
