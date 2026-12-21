import { createElement, type ReactNode } from 'react'
import { t } from '../i18n'

export type SelectionView = 'main' | 'model' | 'harness'

export let selectionStylesInstalled = false

export function installSelectionStyles(): void {
  if (typeof document === 'undefined' || selectionStylesInstalled) return
  selectionStylesInstalled = true
  if (document.getElementById('aw-selection-styles') !== null) return
  const style = document.createElement('style')
  style.id = 'aw-selection-styles'
  style.textContent = `
.aw-picker-overlay {
  position: fixed;
  inset: 0;
  z-index: 260;
  display: flex;
  align-items: flex-end;
  justify-content: center;
  background: rgba(0, 0, 0, 0.38);
  -webkit-tap-highlight-color: transparent;
  animation: aw-picker-fade 0.16s ease-out;
}
.aw-picker {
  position: relative;
  display: flex;
  flex-direction: column;
  width: 100%;
  max-width: 100%;
  max-height: 86vh;
  max-height: min(88dvh, 760px);
  box-sizing: border-box;
  border: 1px solid var(--dsw-alias-border-l1, rgba(0, 0, 0, 0.08));
  border-bottom: 0;
  border-radius: 20px 20px 0 0;
  background: var(--dsw-alias-bg-layer-1, #fcfdff);
  color: var(--dsw-alias-label-primary, #1d1d1f);
  box-shadow: 0 -12px 40px rgba(0, 0, 0, 0.24);
  overflow: hidden;
  outline: none;
  padding-bottom: env(safe-area-inset-bottom, 0px);
  animation: aw-picker-sheet-in 0.2s cubic-bezier(0.2, 0.8, 0.2, 1);
}
.aw-picker *,
.aw-picker *::before,
.aw-picker *::after { box-sizing: border-box; }
.aw-picker-header {
  flex: none;
  display: grid;
  grid-template-columns: minmax(64px, 1fr) auto minmax(64px, 1fr);
  align-items: center;
  gap: 8px;
  min-height: 48px;
  padding: 8px 10px 6px 8px;
  border-bottom: 1px solid var(--dsw-alias-border-l1, rgba(0, 0, 0, 0.06));
}
.aw-picker-back {
  justify-self: start;
  display: inline-flex;
  align-items: center;
  gap: 2px;
  height: 36px;
  padding: 0 8px 0 2px;
  border: 0;
  border-radius: 10px;
  background: transparent;
  color: var(--dsw-alias-label-primary, #1d1d1f);
  font: inherit;
  font-size: 14px;
  font-weight: 500;
  line-height: 20px;
  cursor: pointer;
  -webkit-tap-highlight-color: transparent;
}
.aw-picker-back:hover { background: var(--dsw-alias-interactive-bg-hover, rgba(38, 49, 72, 0.06)); }
.aw-picker-back:active { background: var(--dsw-alias-interactive-bg-active, rgba(38, 49, 72, 0.1)); }
.aw-picker-back:disabled { opacity: 0.45; cursor: default; }
.aw-picker-back-icon {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 20px;
  height: 20px;
}
.aw-picker-title {
  grid-column: 2;
  margin: 0;
  max-width: min(58vw, 320px);
  overflow: hidden;
  color: var(--dsw-alias-label-primary, #1d1d1f);
  font-size: 15px;
  font-weight: 650;
  line-height: 20px;
  letter-spacing: -0.01em;
  text-align: center;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.aw-picker-body {
  display: flex;
  flex: 1 1 auto;
  flex-direction: column;
  min-height: 0;
  overflow: hidden;
}
.aw-picker-main {
  display: flex;
  flex: 1 1 auto;
  flex-direction: column;
  gap: 18px;
  min-height: 0;
  padding: 16px 16px 20px;
  overflow-y: auto;
  overscroll-behavior: contain;
  -webkit-overflow-scrolling: touch;
}
.aw-picker-section { display: flex; flex-direction: column; gap: 8px; min-width: 0; }
.aw-picker-section-label {
  padding: 0 2px;
  color: var(--dsw-alias-label-secondary, #61666b);
  font-size: 12px;
  font-weight: 600;
  line-height: 16px;
  letter-spacing: 0.02em;
}
.aw-picker-field {
  display: grid;
  grid-template-columns: minmax(0, 1fr) auto;
  align-items: center;
  gap: 10px;
  width: 100%;
  min-height: 48px;
  padding: 11px 12px 11px 14px;
  border: 1px solid var(--dsw-alias-border-l2, rgba(0, 0, 0, 0.1));
  border-radius: 12px;
  background: var(--dsw-alias-interactive-bg-hover, rgba(38, 49, 72, 0.05));
  color: var(--dsw-alias-label-primary, #1d1d1f);
  font: inherit;
  text-align: left;
  cursor: pointer;
  transition: background-color 0.12s ease, border-color 0.12s ease;
  -webkit-tap-highlight-color: transparent;
}
.aw-picker-field:hover { border-color: var(--dsw-alias-border-l3, rgba(0, 0, 0, 0.14)); }
.aw-picker-field:active { background: var(--dsw-alias-interactive-bg-active, rgba(38, 49, 72, 0.1)); }
.aw-picker-field:disabled { opacity: 0.55; cursor: default; }
.aw-picker-field-value {
  min-width: 0;
  color: var(--dsw-alias-label-primary, #1d1d1f);
  font-size: 14px;
  font-weight: 600;
  line-height: 20px;
  overflow-wrap: anywhere;
}
.aw-picker-field-value[data-empty="true"] {
  color: var(--dsw-alias-label-tertiary, #8a8f98);
  font-weight: 500;
}
.aw-picker-field-chevron {
  display: inline-flex;
  flex: none;
  color: var(--dsw-alias-label-tertiary, #8a8f98);
}
.aw-picker-input {
  width: 100%;
  height: 44px;
  padding: 0 12px;
  border: 1px solid var(--dsw-alias-border-l3, rgba(0, 0, 0, 0.14));
  border-radius: 12px;
  background: var(--dsw-alias-bg-layer-1, #fff);
  color: var(--dsw-alias-label-primary, #1d1d1f);
  font: inherit;
  font-size: 14px;
  outline: none;
  -webkit-appearance: none;
  appearance: none;
}
.aw-picker-input::placeholder { color: var(--dsw-alias-label-tertiary, #8a8f98); }
.aw-picker-input:focus {
  border-color: var(--dsw-alias-state-business-primary, #2f6fed);
  box-shadow: 0 0 0 3px rgba(47, 111, 237, 0.16);
}
.aw-picker-chips { display: flex; flex-wrap: wrap; gap: 8px; }
.aw-picker-chip {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  min-height: 36px;
  padding: 0 14px;
  border: 1px solid var(--dsw-alias-border-l2, rgba(0, 0, 0, 0.12));
  border-radius: 999px;
  background: transparent;
  color: var(--dsw-alias-label-primary, #1d1d1f);
  font: inherit;
  font-size: 13px;
  font-weight: 500;
  line-height: 18px;
  cursor: pointer;
  transition: background-color 0.12s ease, border-color 0.12s ease, color 0.12s ease;
  -webkit-tap-highlight-color: transparent;
}
.aw-picker-chip:hover { background: var(--dsw-alias-interactive-bg-hover, rgba(38, 49, 72, 0.06)); }
.aw-picker-chip[aria-checked="true"] {
  border-color: var(--dsw-alias-state-business-primary, #2f6fed);
  background: var(--dsw-alias-state-business-tertiary, #e4edfd);
  color: var(--dsw-alias-state-business-primary, #2f6fed);
  font-weight: 600;
}
.aw-picker-chip:disabled { opacity: 0.5; cursor: default; }
.aw-picker-options { display: flex; flex-direction: column; gap: 8px; }
.aw-picker-radio {
  display: inline-flex;
  flex: none;
  align-items: center;
  justify-content: center;
  width: 18px;
  height: 18px;
  border: 1.5px solid var(--dsw-alias-border-l4, rgba(0, 0, 0, 0.24));
  border-radius: 50%;
  color: var(--dsw-alias-label-primary-inverted, #fff);
  transition: background-color 0.12s ease, border-color 0.12s ease;
}
[aria-checked="true"] > .aw-picker-radio {
  border-color: var(--dsw-alias-state-business-primary, #2f6fed);
  background: var(--dsw-alias-state-business-primary, #2f6fed);
}
.aw-picker-card-option {
  display: flex;
  align-items: flex-start;
  gap: 10px;
  width: 100%;
  padding: 11px 12px;
  border: 1px solid var(--dsw-alias-border-l2, rgba(0, 0, 0, 0.1));
  border-radius: 12px;
  background: transparent;
  color: inherit;
  font: inherit;
  text-align: left;
  cursor: pointer;
  transition: background-color 0.12s ease, border-color 0.12s ease;
  -webkit-tap-highlight-color: transparent;
}
.aw-picker-card-option:hover { background: var(--dsw-alias-interactive-bg-hover, rgba(38, 49, 72, 0.05)); }
.aw-picker-card-option[aria-checked="true"] {
  border-color: var(--dsw-alias-state-business-primary, #2f6fed);
  background: var(--dsw-alias-state-business-tertiary, #e4edfd);
}
.aw-picker-card-option:disabled { opacity: 0.55; cursor: default; }
.aw-picker-option-body { display: flex; flex: 1 1 auto; flex-direction: column; gap: 2px; min-width: 0; }
.aw-picker-option-label {
  color: var(--dsw-alias-label-primary, #1d1d1f);
  font-size: 13px;
  font-weight: 600;
  line-height: 18px;
  overflow-wrap: anywhere;
}
.aw-picker-option-desc {
  color: var(--dsw-alias-label-secondary, #61666b);
  font-size: 12px;
  line-height: 17px;
  overflow-wrap: anywhere;
}
.aw-picker-inline-empty {
  padding: 2px 2px 0;
  color: var(--dsw-alias-label-tertiary, #8a8f98);
  font-size: 12px;
  line-height: 18px;
}
.aw-picker-pane {
  display: flex;
  flex: 1 1 auto;
  flex-direction: column;
  min-height: 0;
}
.aw-picker-searchbar { flex: none; padding: 10px 16px 6px; }
.aw-picker-search { position: relative; display: flex; align-items: center; }
.aw-picker-search-icon {
  position: absolute;
  left: 11px;
  display: inline-flex;
  color: var(--dsw-alias-label-tertiary, #8a8f98);
  pointer-events: none;
}
.aw-picker-search-input {
  width: 100%;
  height: 40px;
  padding: 0 38px 0 34px;
  border: 1px solid transparent;
  border-radius: 10px;
  background: var(--dsw-alias-interactive-bg-hover, rgba(38, 49, 72, 0.06));
  color: var(--dsw-alias-label-primary, #1d1d1f);
  font: inherit;
  font-size: 14px;
  outline: none;
  -webkit-appearance: none;
  appearance: none;
}
.aw-picker-search-input::placeholder { color: var(--dsw-alias-label-tertiary, #8a8f98); }
.aw-picker-search-input:focus {
  border-color: var(--dsw-alias-state-business-primary, #2f6fed);
  background: var(--dsw-alias-bg-layer-1, #fff);
  box-shadow: 0 0 0 3px rgba(47, 111, 237, 0.16);
}
.aw-picker-search-clear {
  position: absolute;
  right: 5px;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 30px;
  height: 30px;
  border: 0;
  border-radius: 50%;
  background: transparent;
  color: var(--dsw-alias-label-secondary, #61666b);
  cursor: pointer;
}
.aw-picker-search-clear:hover { background: var(--dsw-alias-interactive-bg-hover, rgba(38, 49, 72, 0.08)); }
.aw-picker-list {
  flex: 1 1 auto;
  min-height: 0;
  padding: 0 8px 10px;
  overflow-y: auto;
  overscroll-behavior: contain;
  -webkit-overflow-scrolling: touch;
}
.aw-picker-list[data-empty="true"] { display: flex; align-items: flex-start; justify-content: center; }
.aw-picker-group + .aw-picker-group { margin-top: 2px; }
.aw-picker-group-title {
  position: sticky;
  top: 0;
  z-index: 1;
  margin: 0;
  padding: 9px 10px 5px;
  background: var(--dsw-alias-bg-layer-1, #fcfdff);
  color: var(--dsw-alias-label-secondary, #61666b);
  font-size: 11px;
  font-weight: 650;
  line-height: 15px;
  letter-spacing: 0.03em;
}
.aw-picker-option {
  display: flex;
  align-items: flex-start;
  gap: 10px;
  width: 100%;
  min-height: 48px;
  padding: 12px 10px;
  border: 0;
  border-radius: 10px;
  background: transparent;
  color: inherit;
  font: inherit;
  text-align: left;
  cursor: pointer;
  transition: background-color 0.12s ease;
  -webkit-tap-highlight-color: transparent;
}
.aw-picker-option:hover { background: var(--dsw-alias-interactive-bg-hover, rgba(38, 49, 72, 0.06)); }
.aw-picker-option:active { background: var(--dsw-alias-interactive-bg-active, rgba(38, 49, 72, 0.1)); }
.aw-picker-option[aria-checked="true"] { background: var(--dsw-alias-interactive-bg-hover, rgba(38, 49, 72, 0.06)); }
.aw-picker-option .aw-picker-option-label { font-weight: 500; }
.aw-picker-option[aria-checked="true"] .aw-picker-option-label {
  color: var(--dsw-alias-state-business-primary, #2f6fed);
  font-weight: 650;
}
.aw-picker-empty {
  padding: 30px 16px;
  color: var(--dsw-alias-label-tertiary, #8a8f98);
  font-size: 13px;
  line-height: 20px;
  text-align: center;
}
.aw-picker-error {
  flex: none;
  margin: 0 16px 10px;
  padding: 9px 12px;
  border-radius: 10px;
  background: var(--dsw-alias-interactive-bg-hover-danger, rgba(236, 19, 19, 0.06));
  color: var(--dsw-alias-state-error-primary, #d33);
  font-size: 12px;
  line-height: 17px;
  overflow-wrap: anywhere;
}
.aw-picker-footer {
  flex: none;
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 10px 16px 12px;
  border-top: 1px solid var(--dsw-alias-border-l1, rgba(0, 0, 0, 0.06));
  background: var(--dsw-alias-bg-layer-1, #fcfdff);
}
.aw-picker-button {
  display: inline-flex;
  flex: 1 1 0;
  align-items: center;
  justify-content: center;
  height: 42px;
  border: 0;
  border-radius: 999px;
  font: inherit;
  font-size: 14px;
  font-weight: 600;
  line-height: 20px;
  cursor: pointer;
  transition: background-color 0.12s ease, opacity 0.12s ease;
  -webkit-tap-highlight-color: transparent;
}
.aw-picker-button--ghost {
  background: var(--dsw-alias-interactive-bg-hover, rgba(38, 49, 72, 0.06));
  color: var(--dsw-alias-label-primary, #1d1d1f);
}
.aw-picker-button--ghost:hover { background: var(--dsw-alias-interactive-bg-active, rgba(38, 49, 72, 0.1)); }
.aw-picker-button--primary {
  background: var(--dsw-alias-state-business-primary, #2f6fed);
  color: var(--dsw-alias-label-primary-inverted, #fff);
}
.aw-picker-button--primary:hover { filter: brightness(1.04); }
.aw-picker-button:disabled { opacity: 0.5; cursor: default; filter: none; }
.aw-picker button:focus-visible,
.aw-picker input:focus-visible {
  outline: 2px solid var(--dsw-alias-state-business-primary, #2f6fed);
  outline-offset: 2px;
}
.aw-picker-input:focus-visible,
.aw-picker-search-input:focus-visible { outline: none; }
@media (min-width: 641px) {
  .aw-picker-overlay { align-items: center; padding: 24px; }
  .aw-picker {
    width: min(440px, 100%);
    max-height: min(86dvh, 720px);
    padding-bottom: 0;
    border-bottom: 1px solid var(--dsw-alias-border-l1, rgba(0, 0, 0, 0.08));
    border-radius: 18px;
    box-shadow: 0 24px 70px rgba(0, 0, 0, 0.28);
    animation: aw-picker-dialog-in 0.18s ease-out;
  }
  .aw-picker-title { max-width: 280px; }
}
@media (pointer: coarse) {
  .aw-picker-input,
  .aw-picker-search-input { font-size: 16px; }
}
@media (prefers-reduced-motion: reduce) {
  .aw-picker-overlay,
  .aw-picker { animation: none; }
  .aw-picker button,
  .aw-picker .aw-picker-field { transition: none; }
}
@keyframes aw-picker-fade { from { opacity: 0; } to { opacity: 1; } }
@keyframes aw-picker-sheet-in { from { opacity: 0.5; transform: translateY(24px); } to { opacity: 1; transform: translateY(0); } }
@keyframes aw-picker-dialog-in { from { opacity: 0; transform: translateY(8px) scale(0.985); } to { opacity: 1; transform: translateY(0) scale(1); } }
`
  document.head.appendChild(style)
}

export function selectionIcon(path: string, size = 18): ReactNode {
  return createElement(
    'svg',
    {
      width: size,
      height: size,
      viewBox: '0 0 24 24',
      fill: 'none',
      stroke: 'currentColor',
      strokeWidth: 1.8,
      strokeLinecap: 'round',
      strokeLinejoin: 'round',
      'aria-hidden': 'true',
    },
    createElement('path', { d: path }),
  )
}
