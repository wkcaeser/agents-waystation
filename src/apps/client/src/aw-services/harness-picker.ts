import { useEffect, useId, useRef, useState, useSyncExternalStore } from 'react'
import { createElement, type ReactNode } from 'react'
import { createPortal } from 'react-dom'
import { t } from '../i18n'
import { getActiveSession, subscribeActiveSession } from '../session-selection'
import type { AwCatalogOption, AwClient } from '../services/aw-client'
import { modelPickerGroups, modelPickerLabel } from '../model-picker'
import type { AwSessionsService } from '../services/aw-sessions-contract'
import { HARNESS_LABELS } from './brand'
import { harnessTargets, loadHarnessTargets, refreshHarnessCatalogs, rememberNewSessionSelection, rememberNewSessionTarget, savedNewSessionSelection } from './harness-targets'
import {
  activatePickerHistoryGuard,
  armPickerHistoryRewind,
  clearPickerHistoryRewind,
} from './picker-history'
import { selectionIcon } from './selection'
import type { SelectionView } from './selection'
import type { createAwClient } from '../services/aw-client'

export function createHarnessPicker(
  client: ReturnType<typeof createAwClient>,
  sessionsService: AwSessionsService,
) {
  const pillStyle = {
    display: 'inline-flex',
    alignItems: 'center',
    gap: '4px',
    height: '28px',
    minWidth: '0',
    padding: '0 8px',
    borderRadius: '999px',
    background: 'var(--dsw-alias-interactive-bg-hover, rgba(38,49,72,.06))',
    color: 'var(--dsw-alias-label-secondary, #61666b)',
    fontSize: '12px',
    whiteSpace: 'nowrap',
    overflow: 'hidden',
  } as const
  const labelStyle = { minWidth: '0', overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' } as const
  return function HarnessPicker(props?: { sessionId?: string }): unknown {
    const state = useSyncExternalStore(harnessTargets.subscribe, harnessTargets.getSnapshot)
    const routeSession = useSyncExternalStore(subscribeActiveSession, getActiveSession)
    const sessionId =
      props !== undefined && typeof props.sessionId === 'string' && props.sessionId !== ''
        ? props.sessionId
        : routeSession
    const readSessionList = (): unknown => sessionsService.list.getSnapshot()
    const sessionList = useSyncExternalStore(
      (onChange: () => void) => sessionsService.list.subscribe(onChange),
      readSessionList,
      readSessionList,
    ) as unknown as {
      byId: Record<
        string,
        {
          blank?: boolean
          projectionValues?: Record<string, unknown>
        }
      >
    }
    const [selectionOpen, setSelectionOpen] = useState(false)
    const [selectionView, setSelectionView] = useState<SelectionView>('main')
    const [modelQuery, setModelQuery] = useState('')
    const [manualModel, setManualModel] = useState(false)
    const [pendingModel, setPendingModel] = useState('')
    const [pendingEffort, setPendingEffort] = useState('')
    const [pendingPermission, setPendingPermission] = useState('')
    const [selectionError, setSelectionError] = useState<string | null>(null)
    const [pendingApply, setPendingApply] = useState(false)
    const [selectionVersion, setSelectionVersion] = useState(0)
    const titleId = useId()
    const triggerRef = useRef<HTMLButtonElement | null>(null)
    const dialogRef = useRef<HTMLDivElement | null>(null)
    const returnFocusRef = useRef<'model' | 'manual-model' | 'harness' | null>(null)
    const wasOpenRef = useRef(false)
    const sessionIdRef = useRef(sessionId)
    const selectionOpenRef = useRef(false)
    const historyGuardRef = useRef(false)
    const historyEntryReleaseRef = useRef<(() => void) | null>(null)
    const suppressPopstateRef = useRef(false)
    const suppressTimerRef = useRef<number | null>(null)
    const pickerUrlRef = useRef('')
    selectionOpenRef.current = selectionOpen
    const releaseHistoryEntry = (): void => {
      historyGuardRef.current = false
      const release = historyEntryReleaseRef.current
      historyEntryReleaseRef.current = null
      release?.()
    }
    const releaseHistoryGuard = (): void => {
      if (!historyGuardRef.current || typeof window === 'undefined') return
      releaseHistoryEntry()
      armPickerHistoryRewind()
      suppressPopstateRef.current = true
      try {
        window.history.back()
      } catch {
        suppressPopstateRef.current = false
        clearPickerHistoryRewind()
        return
      }
      if (suppressTimerRef.current !== null) window.clearTimeout(suppressTimerRef.current)
      suppressTimerRef.current = window.setTimeout(() => {
        suppressPopstateRef.current = false
        suppressTimerRef.current = null
        clearPickerHistoryRewind()
      }, 1200)
    }
    const row = sessionId === null ? undefined : sessionList.byId[sessionId]
    const projection = row?.projectionValues ?? {}
    const sessionHarnessId = typeof projection.harnessId === 'string' ? projection.harnessId : ''
    const sessionHostId = typeof projection.hostId === 'string' ? projection.hostId : ''
    const sessionHarnessKind = typeof projection.harness === 'string' ? projection.harness : ''
    // A draft stops being a draft once its create_session materialised. The
    // route keeps the stable draft id, so the face's real Host target decides:
    // otherwise the new-session Harness control stays squeezed into the composer
    // of a session that is already running.
    const targetIdOf = (
      sessionsService as unknown as { sessionTargetId?: (id: string) => string | null }
    ).sessionTargetId
    const materializedTarget =
      sessionId !== null && typeof targetIdOf === 'function' ? targetIdOf.call(sessionsService, sessionId) : null
    const isDraft = sessionId !== null && sessionId.startsWith('draft:') && materializedTarget === null
    const isRealSession = sessionId !== null && !sessionId.startsWith('draft:')
    // All hooks must run before any early return: the target list arrives
    // asynchronously, and conditional hooks crashed the composer slot with
    // React's "Rendered more hooks than during the previous render".
    useEffect(() => {
      if (state.options.length === 0) void loadHarnessTargets(client)
    }, [state.options.length])
    useEffect(() => {
      if (!isDraft || sessionId === null) return
      const remembered = savedNewSessionSelection(state.selected)
      const face = sessionsService.selectionFor(sessionId)
      if (face === undefined) return
      const seed = {
        ...(remembered.model !== undefined && face.model === '' ? { model: remembered.model } : {}),
        ...(remembered.reasoningEffort !== undefined && face.reasoningEffort === ''
          ? { reasoningEffort: remembered.reasoningEffort }
          : {}),
        ...(remembered.permissionMode !== undefined && face.permissionMode === ''
          ? { permissionMode: remembered.permissionMode }
          : {}),
      }
      if (Object.keys(seed).length === 0) return
      void sessionsService.setSelection(sessionId, seed)
    }, [isDraft, sessionId, state.selected, state.options.length])
    // Closing the picker through a route change must not leave a modal covering
    // the next session.
    useEffect(() => {
      if (sessionIdRef.current === sessionId) return
      sessionIdRef.current = sessionId
      releaseHistoryEntry()
      setSelectionOpen(false)
      setSelectionView('main')
      setModelQuery('')
      setSelectionError(null)
      setPendingApply(false)
    }, [sessionId])
    // Keep Android/browser Back from leaving the app while the selection sheet
    // is open. One same-URL history entry is pushed on open; a popstate (the
    // system Back gesture) dismisses the sheet, and closing through the UI
    // removes that entry again.
    useEffect(() => {
      if (typeof window === 'undefined') return
      const onPopState = (event: PopStateEvent): void => {
        if (suppressPopstateRef.current) {
          suppressPopstateRef.current = false
          if (suppressTimerRef.current !== null) {
            window.clearTimeout(suppressTimerRef.current)
            suppressTimerRef.current = null
          }
          clearPickerHistoryRewind()
          event.stopImmediatePropagation()
          return
        }
        if (!historyGuardRef.current) return
        const currentUrl = window.location.pathname + window.location.search + window.location.hash
        if (currentUrl !== pickerUrlRef.current) {
          releaseHistoryEntry()
          return
        }
        releaseHistoryEntry()
        if (!selectionOpenRef.current) return
        event.stopImmediatePropagation()
        setSelectionOpen(false)
        setSelectionView('main')
        setModelQuery('')
        setSelectionError(null)
        setPendingApply(false)
      }
      window.addEventListener('popstate', onPopState, true)
      return () => {
        window.removeEventListener('popstate', onPopState, true)
        if (suppressTimerRef.current !== null) {
          window.clearTimeout(suppressTimerRef.current)
          suppressTimerRef.current = null
        }
        historyEntryReleaseRef.current?.()
        historyEntryReleaseRef.current = null
        historyGuardRef.current = false
      }
    }, [])
    useEffect(() => {
      if (selectionOpen) {
        wasOpenRef.current = true
        return
      }
      if (!wasOpenRef.current) return
      wasOpenRef.current = false
      triggerRef.current?.focus({ preventScroll: true })
    }, [selectionOpen])
    useEffect(() => {
      if (!selectionOpen || typeof document === 'undefined') return
      const previous = document.body.style.overflow
      document.body.style.overflow = 'hidden'
      return () => {
        document.body.style.overflow = previous
      }
    }, [selectionOpen])
    useEffect(() => {
      if (!selectionOpen) {
        returnFocusRef.current = null
        return
      }
      const timer = window.setTimeout(() => {
        const dialog = dialogRef.current
        if (dialog === null) return
        if (selectionView === 'main' && returnFocusRef.current !== null) {
          const field = returnFocusRef.current
          returnFocusRef.current = null
          const target = dialog.querySelector<HTMLElement>(`[data-aw-picker-field="${field}"]`)
          if (target !== null) {
            target.focus()
            return
          }
        }
        dialog.focus()
      }, 0)
      return () => window.clearTimeout(timer)
    }, [selectionOpen, selectionView])
    useEffect(() => {
      if (!selectionOpen || typeof document === 'undefined') return
      const onKeyDown = (event: KeyboardEvent): void => {
        if (event.key === 'Escape') {
          event.preventDefault()
          event.stopPropagation()
          if (pendingApply) return
          if (selectionView === 'main') {
            releaseHistoryGuard()
            setSelectionOpen(false)
            setSelectionError(null)
            return
          }
          returnFocusRef.current = selectionView === 'model' ? 'model' : 'harness'
          setSelectionView('main')
          setModelQuery('')
          return
        }
        if (event.key !== 'Tab') return
        const dialog = dialogRef.current
        if (dialog === null) return
        const focusable = Array.from(
          dialog.querySelectorAll<HTMLElement>(
            'button:not([disabled]), input:not([disabled]), textarea:not([disabled]), select:not([disabled]), a[href], [tabindex]:not([tabindex="-1"])',
          ),
        ).filter((element) => element.getClientRects().length > 0)
        if (focusable.length === 0) {
          event.preventDefault()
          dialog.focus()
          return
        }
        const first = focusable[0]!
        const last = focusable[focusable.length - 1]!
        const active = document.activeElement
        if (event.shiftKey) {
          if (active === first || !dialog.contains(active) || active === dialog) {
            event.preventDefault()
            last.focus()
          }
        } else if (active === last || !dialog.contains(active)) {
          event.preventDefault()
          first.focus()
        }
      }
      document.addEventListener('keydown', onKeyDown, true)
      return () => document.removeEventListener('keydown', onKeyDown, true)
    }, [selectionOpen, selectionView, pendingApply])
    if (state.options.length === 0) return null
    if (isRealSession && (row === undefined || (row.blank !== true && sessionHarnessId === ''))) {
      return null
    }
    const isExistingSession =
      !isDraft &&
      (isRealSession
        ? row !== undefined && row.blank !== true && sessionHarnessId !== ''
        : materializedTarget !== null)
    // A real but unused Session (blank from the Host) still has to pick its
    // model before the first message, so it keeps the combined settings chip.
    const isConfigurable = isDraft || (isRealSession && row?.blank === true)
    const selectedOption = state.options.find((candidate) => candidate.key === state.selected)
    const rowOption = isExistingSession
      ? state.options.find((candidate) => candidate.harnessId === sessionHarnessId && candidate.hostId === sessionHostId)
      : undefined
    // A just-materialised draft may not have its REST row projections yet; fall
    // back to the target the user actually chose so the model pill still works.
    const activeOption = isDraft ? selectedOption : (rowOption ?? (materializedTarget !== null ? selectedOption : undefined))
    const catalog = activeOption?.catalog
    const modelField = catalog?.fields?.model
    const effortField = catalog?.fields?.reasoningEffort
    const permissionField = catalog?.fields?.permissionMode
    const permissionOptions = permissionField?.options ?? []
    const modelOptions = modelField?.options ?? []
    const modelIsText = (modelField?.type ?? '') === 'text'
    const rawProjectionCapabilities = projection.capabilities
    const projectionCapabilities = Array.isArray(rawProjectionCapabilities)
      ? (rawProjectionCapabilities as unknown[]).filter((value): value is string => typeof value === 'string')
      : rawProjectionCapabilities !== null && typeof rawProjectionCapabilities === 'object'
        ? Object.entries(rawProjectionCapabilities as Record<string, unknown>)
            .filter(([, enabled]) => enabled === true)
            .map(([name]) => name)
        : []
    const serverSelection = client.supports?.('session.selection') === true
    const selectionAvailable = isExistingSession
      ? serverSelection && projectionCapabilities.includes('selection')
      : activeOption?.capabilities.includes('selection') === true
    const faceSelection = sessionId === null ? undefined : sessionsService.selectionFor(sessionId)
    const defaults = catalog?.defaults ?? {}
    // The remembered model configuration of this Harness target seeds a fresh
    // draft, so a new session starts with the same model/effort/permissions.
    const rememberedSelection = isDraft ? savedNewSessionSelection(state.selected) : {}
    // A successful selection.update commits to the session face before the row
    // projection catches up (the REST row only refreshes on the next catalog
    // poll), so the face is the fresher value for an open session. Keep the
    // projected row as the fallback for a session the client has not opened.
    const projectedModel = isExistingSession && typeof projection.model === 'string' ? projection.model : ''
    const projectedEffort =
      isExistingSession && typeof projection.reasoningEffort === 'string' ? projection.reasoningEffort : ''
    const projectedPermission =
      isExistingSession && typeof projection.permissionMode === 'string' ? projection.permissionMode : ''
    const currentModel =
      faceSelection?.model ||
      projectedModel ||
      rememberedSelection.model ||
      (typeof defaults.model === 'string' ? defaults.model : '') ||
      modelOptions[0]?.value ||
      ''
    const currentEffort =
      faceSelection?.reasoningEffort ||
      projectedEffort ||
      rememberedSelection.reasoningEffort ||
      (typeof defaults.reasoningEffort === 'string' ? defaults.reasoningEffort : '')
    const selectedModelOption = modelOptions.find((option) => option.value === currentModel)
    const effortOptions =
      selectedModelOption?.reasoningEfforts?.map((value) => ({
        value,
        label: effortField?.options?.find((option) => option.value === value)?.label ?? value,
      })) ??
      effortField?.options ??
      []
    const currentPermission =
      faceSelection?.permissionMode ||
      projectedPermission ||
      rememberedSelection.permissionMode ||
      (typeof defaults.permissionMode === 'string' ? defaults.permissionMode : '') ||
      permissionOptions[0]?.value ||
      ''
    const modelLabel = selectedModelOption ? modelPickerLabel(selectedModelOption) : currentModel
    const effortLabel = effortOptions.find((option) => option.value === currentEffort)?.label || currentEffort
    const permissionLabel =
      permissionOptions.find((option) => option.value === currentPermission)?.label || currentPermission
    const hasSelection = Boolean(modelField !== undefined || effortField !== undefined || permissionField !== undefined)
    // Drafts may choose every catalog field (including permission-only DSH);
    // open sessions require the harness to implement selection.update.
    const showSelection = hasSelection && (isDraft || selectionAvailable)
    const selectionPrefix = modelField !== undefined || effortField !== undefined ? t('模型', 'Model') : t('权限', 'Permissions')
    void selectionVersion

    // Existing sessions cannot switch Harness; the name moves to the composer
    // dock footer so the composer row only carries the model/selection control.
    // Drafts choose the Harness inside the settings dialog (one readable chip),
    // never as a squeezed second select in the composer row.
    const harnessControl = null

    const modelEffortLabel =
      modelField !== undefined || effortField !== undefined
        ? [modelLabel, effortLabel].filter((value) => value !== '').join(' · ')
        : ''
    const selectionLabel = modelEffortLabel || permissionLabel
    const selectionDescription = [
      modelEffortLabel === '' ? '' : modelEffortLabel,
      permissionField === undefined ? '' : `${t('权限', 'Permissions')} ${permissionLabel}`,
    ].filter((value) => value !== '').join(' · ')
    const draftChipLabel = [
      activeOption?.harnessLabel ?? 'Harness',
      selectionLabel,
    ]
      .filter((value) => value !== '')
      .join(' · ')

    const closeSelection = (): void => {
      if (pendingApply) return
      releaseHistoryGuard()
      setSelectionOpen(false)
      setSelectionView('main')
      setModelQuery('')
      setSelectionError(null)
    }

    const openSelection = (): void => {
      void refreshHarnessCatalogs(client, true)
      if (typeof window !== 'undefined' && !historyGuardRef.current) {
        try {
          const previous = window.history.state
          window.history.pushState(
            {
              ...(typeof previous === 'object' && previous !== null ? (previous as Record<string, unknown>) : {}),
              awPicker: true,
            },
            '',
            window.location.href,
          )
          pickerUrlRef.current = window.location.pathname + window.location.search + window.location.hash
          historyGuardRef.current = true
          historyEntryReleaseRef.current?.()
          historyEntryReleaseRef.current = activatePickerHistoryGuard()
        } catch {
          historyGuardRef.current = false
        }
      }
      setPendingModel(currentModel)
      setManualModel(false)
      setPendingEffort(currentEffort)
      setPendingPermission(currentPermission)
      setSelectionError(null)
      setModelQuery('')
      setSelectionView('main')
      setPendingApply(false)
      returnFocusRef.current = null
      setSelectionOpen(true)
    }

    const showSubview = (next: 'model' | 'harness'): void => {
      if (pendingApply) return
      if (next === 'model') void refreshHarnessCatalogs(client)
      setModelQuery('')
      setSelectionError(null)
      setSelectionView(next)
    }

    const goBack = (): void => {
      if (pendingApply) return
      if (selectionView === 'main') {
        closeSelection()
        return
      }
      returnFocusRef.current = selectionView === 'model' ? 'model' : 'harness'
      setModelQuery('')
      setSelectionError(null)
      setSelectionView('main')
    }

    // The pending model, not the committed one, drives the effort choices: a
    // newly picked model can advertise a different set than the old one.
    const pendingModelOption = modelOptions.find((option) => option.value === pendingModel)
    const pendingModelLabel = pendingModelOption ? modelPickerLabel(pendingModelOption) : pendingModel
    const pendingEffortOptions =
      pendingModelOption?.reasoningEfforts?.map((value) => {
        const matched = effortField?.options?.find((option) => option.value === value)
        return {
          value,
          label: matched?.label ?? value,
          description: matched?.description ?? '',
        }
      }) ??
      (effortField?.options ?? []).map((option) => ({
        value: option.value,
        label: option.label,
        description: option.description ?? '',
      }))
    const effortChoices =
      pendingEffortOptions.length === 0
        ? []
        : pendingEffortOptions.some((option) => option.value === pendingEffort)
          ? pendingEffortOptions
          : [
              ...(pendingEffort === '' ? [] : [{ value: pendingEffort, label: pendingEffort, description: '' }]),
              { value: '', label: t('默认', 'Default'), description: '' },
              ...pendingEffortOptions,
            ]

    const chooseModel = (option: AwCatalogOption): void => {
      if (pendingApply) return
      if (option.value !== pendingModel) {
        setPendingModel(option.value)
        const fallbackEffort = option.defaultReasoningEffort ?? option.reasoningEfforts?.[0] ?? ''
        setPendingEffort(fallbackEffort)
      }
      setManualModel(false)
      setSelectionError(null)
      setModelQuery('')
      returnFocusRef.current = 'model'
      setSelectionView('main')
    }

    const chooseHarness = (key: string): void => {
      if (pendingApply) return
      const option = state.options.find((candidate) => candidate.key === key)
      if (option === undefined) return
      if (key !== state.selected) {
        harnessTargets.set({ ...state, selected: key })
        rememberNewSessionTarget(key)
        client.selectHost?.(option.hostId, option.harnessId)
        const stored = savedNewSessionSelection(key)
        const nextDefaults = option.catalog?.defaults ?? {}
        const next = {
          model: stored.model ?? (typeof nextDefaults.model === 'string' ? nextDefaults.model : ''),
          reasoningEffort:
            stored.reasoningEffort ??
            (typeof nextDefaults.reasoningEffort === 'string' ? nextDefaults.reasoningEffort : ''),
          permissionMode:
            stored.permissionMode ??
            (typeof nextDefaults.permissionMode === 'string' ? nextDefaults.permissionMode : ''),
        }
        setPendingModel(next.model)
        setManualModel(false)
        setPendingEffort(next.reasoningEffort)
        setPendingPermission(next.permissionMode)
        setSelectionError(null)
        rememberNewSessionSelection(key, next)
        if (sessionId !== null) void sessionsService.setSelection(sessionId, next)
      }
      setModelQuery('')
      returnFocusRef.current = 'harness'
      setSelectionView('main')
    }

    const applySelection = async (): Promise<void> => {
      if (sessionId === null || pendingApply) return
      setPendingApply(true)
      setSelectionError(null)
      try {
        const result = await sessionsService.setSelection(sessionId, {
          model: pendingModel,
          reasoningEffort: pendingEffort,
          permissionMode: pendingPermission,
        })
        if (!result.ok) {
          setSelectionError(`${result.error.code}: ${result.error.message}`)
          return
        }
        if (isDraft && state.selected !== '') {
          rememberNewSessionSelection(state.selected, {
            model: pendingModel,
            reasoningEffort: pendingEffort,
            permissionMode: pendingPermission,
          })
        }
        setSelectionVersion((value) => value + 1)
        releaseHistoryGuard()
        setSelectionOpen(false)
        setSelectionView('main')
        setModelQuery('')
      } catch (error) {
        const message = error instanceof Error && error.message !== '' ? error.message : String(error)
        setSelectionError(message || t('应用失败，请重试。', 'Could not apply; please try again.'))
      } finally {
        setPendingApply(false)
      }
    }

    const moveListFocus = (event: { key: string; preventDefault: () => void }): void => {
      if (event.key !== 'ArrowDown' && event.key !== 'ArrowUp' && event.key !== 'Home' && event.key !== 'End') return
      const dialog = dialogRef.current
      if (dialog === null) return
      const options = Array.from(dialog.querySelectorAll<HTMLElement>('[data-aw-picker-option]')).filter(
        (element) => element.getClientRects().length > 0,
      )
      if (options.length === 0) return
      const active = document.activeElement
      let index = active instanceof HTMLElement ? options.indexOf(active) : -1
      if (index < 0) {
        const checked = options.findIndex((option) => option.getAttribute('aria-checked') === 'true')
        if (event.key === 'ArrowUp' || event.key === 'End') index = options.length - 1
        else if (event.key === 'Home') index = 0
        else index = checked >= 0 ? checked : 0
      } else if (event.key === 'ArrowDown') {
        index = (index + 1) % options.length
      } else if (event.key === 'ArrowUp') {
        index = (index - 1 + options.length) % options.length
      } else if (event.key === 'Home') {
        index = 0
      } else {
        index = options.length - 1
      }
      event.preventDefault()
      options[index]?.focus()
    }

    const handleSearchKeyDown = (event: { key: string; preventDefault: () => void }): void => {
      if (event.key !== 'ArrowDown' && event.key !== 'ArrowUp') return
      moveListFocus(event)
    }

    const mainSections: ReactNode[] = []
    if (isDraft) {
      mainSections.push(
        createElement(
          'div',
          { key: 'harness', className: 'aw-picker-section' },
          createElement('div', { className: 'aw-picker-section-label' }, 'Harness'),
          createElement(
            'button',
            {
              type: 'button',
              className: 'aw-picker-field',
              'data-aw-picker-field': 'harness',
              disabled: pendingApply,
              onClick: () => showSubview('harness'),
            },
            createElement(
              'span',
              { className: 'aw-picker-field-value', 'data-empty': activeOption?.label === undefined ? 'true' : undefined },
              activeOption?.label || t('选择 Harness', 'Choose a Harness'),
            ),
            createElement(
              'span',
              { className: 'aw-picker-field-chevron', 'aria-hidden': 'true' },
              selectionIcon('M9 18l6-6-6-6', 16),
            ),
          ),
        ),
      )
    }
    if (modelField !== undefined) {
      mainSections.push(
        createElement(
          'div',
          { key: 'model', className: 'aw-picker-section' },
          createElement('div', { className: 'aw-picker-section-label' }, t('模型', 'Model')),
          modelIsText && modelOptions.length === 0
            ? null
            : createElement(
                'button',
                {
                  type: 'button',
                  className: 'aw-picker-field',
                  'data-aw-picker-field': 'model',
                  disabled: pendingApply || modelOptions.length === 0,
                  onClick: () => showSubview('model'),
                },
                createElement(
                  'span',
                  {
                    className: 'aw-picker-field-value',
                    'data-empty': pendingModelLabel === '' ? 'true' : undefined,
                  },
                  modelOptions.length === 0
                    ? t('暂无可用模型', 'No models available')
                    : pendingModelLabel || t('选择模型', 'Choose a model'),
                ),
                createElement(
                  'span',
                  { className: 'aw-picker-field-chevron', 'aria-hidden': 'true' },
                  selectionIcon('M9 18l6-6-6-6', 16),
                ),
              ),
          modelIsText && (modelOptions.length === 0 || manualModel)
            ? createElement('input', {
                type: 'text',
                className: 'aw-picker-input',
                value: pendingModel,
                placeholder: modelField.placeholder || t('模型 ID', 'Model ID'),
                'aria-label': t('模型 ID', 'Model ID'),
                'data-aw-picker-field': 'manual-model',
                'data-aw-picker-model-input': 'true',
                autoComplete: 'off',
                spellCheck: false,
                disabled: pendingApply,
                onChange: (event: { currentTarget: { value: string } }) => {
                  setPendingModel(event.currentTarget.value)
                  setManualModel(true)
                  setSelectionError(null)
                },
              })
            : null,
        ),
      )
    }
    if (effortField !== undefined && effortChoices.length > 0) {
      const effortLabelId = `${titleId}-effort`
      mainSections.push(
        createElement(
          'div',
          { key: 'effort', className: 'aw-picker-section' },
          createElement('div', { id: effortLabelId, className: 'aw-picker-section-label' }, t('推理强度', 'Reasoning effort')),
          createElement(
            'div',
            { className: 'aw-picker-chips', role: 'radiogroup', 'aria-labelledby': effortLabelId },
            ...effortChoices.map((option) =>
              createElement(
                'button',
                {
                  key: `effort:${option.value}`,
                  type: 'button',
                  role: 'radio',
                  className: 'aw-picker-chip',
                  'aria-checked': option.value === pendingEffort,
                  'data-aw-picker-effort': option.value,
                  disabled: pendingApply,
                  title: option.description === '' ? undefined : option.description,
                  onClick: () => {
                    setPendingEffort(option.value)
                    setSelectionError(null)
                  },
                },
                option.label,
              ),
            ),
          ),
        ),
      )
    }
    if (permissionField !== undefined) {
      const permissionLabelId = `${titleId}-permission`
      mainSections.push(
        createElement(
          'div',
          { key: 'permission', className: 'aw-picker-section' },
          createElement('div', { id: permissionLabelId, className: 'aw-picker-section-label' }, t('权限', 'Permissions')),
          permissionOptions.length === 0
            ? createElement(
                'div',
                { className: 'aw-picker-inline-empty' },
                t('该 Harness 未提供可选权限', 'This Harness offers no permission choices'),
              )
            : createElement(
                'div',
                { className: 'aw-picker-options', role: 'radiogroup', 'aria-labelledby': permissionLabelId },
                ...permissionOptions.map((option) => {
                  const checked = option.value === pendingPermission
                  return createElement(
                    'button',
                    {
                      key: `permission:${option.value}`,
                      type: 'button',
                      role: 'radio',
                      className: 'aw-picker-card-option',
                      'aria-checked': checked,
                      'data-aw-picker-permission': option.value,
                      disabled: pendingApply,
                      onClick: () => {
                        setPendingPermission(option.value)
                        setSelectionError(null)
                      },
                    },
                    createElement(
                      'span',
                      { className: 'aw-picker-radio', 'aria-hidden': 'true' },
                      checked ? selectionIcon('M20 6L9 17l-5-5', 12) : null,
                    ),
                    createElement(
                      'span',
                      { className: 'aw-picker-option-body' },
                      createElement('span', { className: 'aw-picker-option-label' }, option.label),
                      option.description === undefined || option.description === ''
                        ? null
                        : createElement('span', { className: 'aw-picker-option-desc' }, option.description),
                    ),
                  )
                }),
              ),
        ),
      )
    }

    const mainBody = createElement(
      'div',
      { className: 'aw-picker-body' },
      createElement('div', { className: 'aw-picker-main' }, ...mainSections),
    )

    const modelGroups = selectionView === 'model' ? modelPickerGroups(modelOptions, modelQuery) : []
    const renderModelOption = (option: AwCatalogOption): ReactNode => {
      const checked = option.value === pendingModel
      return createElement(
        'button',
        {
          key: `model:${option.value}`,
          type: 'button',
          role: 'radio',
          className: 'aw-picker-option',
          'aria-checked': checked,
          'data-aw-picker-option': option.value,
          title: option.value,
          onClick: () => chooseModel(option),
        },
        createElement(
          'span',
          { className: 'aw-picker-radio', 'aria-hidden': 'true' },
          checked ? selectionIcon('M20 6L9 17l-5-5', 12) : null,
        ),
        createElement(
          'span',
          { className: 'aw-picker-option-body' },
          createElement('span', { className: 'aw-picker-option-label' }, modelPickerLabel(option)),
          option.description === undefined || option.description === ''
            ? null
            : createElement('span', { className: 'aw-picker-option-desc' }, option.description),
        ),
      )
    }
    const modelSearch = modelOptions.length > 0
      ? createElement(
          'div',
          { className: 'aw-picker-searchbar' },
          createElement(
            'div',
            { className: 'aw-picker-search' },
            createElement(
              'span',
              { className: 'aw-picker-search-icon', 'aria-hidden': 'true' },
              selectionIcon('M11 19a8 8 0 1 0 0-16 8 8 0 0 0 0 16zM21 21l-4.35-4.35', 16),
            ),
            createElement('input', {
              type: 'text',
              className: 'aw-picker-search-input',
              value: modelQuery,
              placeholder: t('搜索模型', 'Search models'),
              'aria-label': t('搜索模型', 'Search models'),
              'data-aw-picker-search': 'true',
              autoComplete: 'off',
              spellCheck: false,
              enterKeyHint: 'search',
              onKeyDown: handleSearchKeyDown,
              onChange: (event: { currentTarget: { value: string } }) => setModelQuery(event.currentTarget.value),
            }),
            modelQuery === ''
              ? null
              : createElement(
                  'button',
                  {
                    type: 'button',
                    className: 'aw-picker-search-clear',
                    'aria-label': t('清除搜索', 'Clear search'),
                    onClick: () => {
                      setModelQuery('')
                      dialogRef.current?.querySelector<HTMLInputElement>('[data-aw-picker-search]')?.focus()
                    },
                  },
                  selectionIcon('M18 6L6 18M6 6l12 12', 14),
                ),
          ),
        )
      : null
    const modelList =
      modelGroups.length === 0
        ? createElement(
            'div',
            { className: 'aw-picker-list', 'data-empty': 'true' },
            createElement(
              'div',
              { className: 'aw-picker-empty' },
              modelOptions.length === 0
                ? t('暂无可用模型', 'No models available')
                : t('没有匹配的模型', 'No matching models'),
            ),
          )
        : createElement(
            'div',
            {
              className: 'aw-picker-list',
              role: 'radiogroup',
              'aria-label': t('模型', 'Model'),
              onKeyDown: moveListFocus,
            },
            ...modelGroups.map((group, index) => {
              const groupId = `${titleId}-model-group-${index}`
              return createElement(
                'div',
                {
                  key: `model-group:${group.title}`,
                  className: 'aw-picker-group',
                  ...(group.title === '' ? {} : { role: 'group', 'aria-labelledby': groupId }),
                },
                group.title === ''
                  ? null
                  : createElement('div', { id: groupId, className: 'aw-picker-group-title' }, group.title),
                ...group.options.map(renderModelOption),
              )
            }),
          )
    const modelPane = createElement('div', { className: 'aw-picker-pane' }, modelSearch, modelList)

    const harnessGroups: Array<{ title: string; options: Array<(typeof state.options)[number]> }> = []
    for (const option of state.options) {
      const title = option.hostLabel || t('主机', 'Host')
      const lastGroup = harnessGroups[harnessGroups.length - 1]
      if (lastGroup !== undefined && lastGroup.title === title) lastGroup.options.push(option)
      else harnessGroups.push({ title, options: [option] })
    }
    const harnessList = createElement(
      'div',
      {
        className: 'aw-picker-list',
        role: 'radiogroup',
        'aria-label': 'Harness',
        onKeyDown: moveListFocus,
      },
      ...harnessGroups.map((group, index) => {
        const groupId = `${titleId}-harness-group-${index}`
        return createElement(
          'div',
          {
            key: `harness-group:${group.title}:${index}`,
            className: 'aw-picker-group',
            role: 'group',
            'aria-labelledby': groupId,
          },
          createElement('div', { id: groupId, className: 'aw-picker-group-title' }, group.title),
          ...group.options.map((option) => {
            const checked = option.key === state.selected
            return createElement(
              'button',
              {
                key: `harness:${option.key}`,
                type: 'button',
                role: 'radio',
                className: 'aw-picker-option',
                'aria-checked': checked,
                'data-aw-picker-option': option.key,
                onClick: () => chooseHarness(option.key),
              },
              createElement(
                'span',
                { className: 'aw-picker-radio', 'aria-hidden': 'true' },
                checked ? selectionIcon('M20 6L9 17l-5-5', 12) : null,
              ),
              createElement(
                'span',
                { className: 'aw-picker-option-body' },
                createElement('span', { className: 'aw-picker-option-label' }, option.harnessLabel || option.label),
              ),
            )
          }),
        )
      }),
    )

    const dialogTitle =
      selectionView === 'harness'
        ? t('选择 Harness', 'Choose a Harness')
        : selectionView === 'model'
          ? t('选择模型', 'Choose a model')
          : isDraft
            ? t('Harness 与模型选项', 'Harness & model options')
            : t('模型与选项', 'Model & options')

    const header = createElement(
      'div',
      { className: 'aw-picker-header' },
      createElement(
        'button',
        {
          type: 'button',
          className: 'aw-picker-back',
          'data-aw-picker-back': selectionView,
          disabled: pendingApply,
          onClick: goBack,
        },
        createElement(
          'span',
          { className: 'aw-picker-back-icon', 'aria-hidden': 'true' },
          selectionIcon('M15 18l-6-6 6-6', 20),
        ),
        createElement('span', {}, t('返回', 'Back')),
      ),
      createElement('h2', { id: titleId, className: 'aw-picker-title' }, dialogTitle),
    )

    const body =
      selectionView === 'model'
        ? createElement('div', { className: 'aw-picker-body' }, modelPane)
        : selectionView === 'harness'
          ? createElement('div', { className: 'aw-picker-body' }, harnessList)
          : mainBody

    const errorBanner =
      selectionError === null || selectionView !== 'main'
        ? null
        : createElement('div', { role: 'alert', className: 'aw-picker-error' }, selectionError)

    const footer =
      selectionView === 'main'
        ? createElement(
            'div',
            { className: 'aw-picker-footer' },
            createElement(
              'button',
              {
                type: 'button',
                className: 'aw-picker-button aw-picker-button--ghost',
                'data-aw-picker-cancel': 'true',
                disabled: pendingApply,
                onClick: closeSelection,
              },
              t('取消', 'Cancel'),
            ),
            createElement(
              'button',
              {
                type: 'button',
                className: 'aw-picker-button aw-picker-button--primary',
                'data-aw-picker-apply': 'true',
                disabled: pendingApply,
                onClick: () => {
                  void applySelection()
                },
              },
              pendingApply ? t('应用中…', 'Applying…') : t('应用', 'Apply'),
            ),
          )
        : selectionView === 'model' && modelIsText
          ? createElement(
              'div',
              { className: 'aw-picker-footer' },
              createElement(
                'button',
                {
                  type: 'button',
                  className: 'aw-picker-button aw-picker-button--ghost',
                  'data-aw-picker-manual-model': 'true',
                  onClick: () => {
                    setManualModel(true)
                    setModelQuery('')
                    returnFocusRef.current = 'manual-model'
                    setSelectionView('main')
                  },
                },
                t('手动输入模型 ID', 'Enter model ID manually'),
              ),
            )
          : null

    const selectionOverlay =
      !selectionOpen || typeof document === 'undefined'
        ? null
        : createPortal(
            createElement(
              'div',
              {
                className: 'aw-picker-overlay',
                'data-aw-selection-overlay': 'true',
                onClick: (event: { target: EventTarget; currentTarget: EventTarget }) => {
                  if (event.target === event.currentTarget) closeSelection()
                },
              },
              createElement(
                'div',
                {
                  ref: dialogRef,
                  role: 'dialog',
                  'aria-modal': 'true',
                  'aria-labelledby': titleId,
                  'aria-busy': pendingApply ? 'true' : undefined,
                  'data-aw-selection-dialog': 'true',
                  'data-aw-selection-view': selectionView,
                  tabIndex: -1,
                  className: 'aw-picker',
                  onClick: (event: { stopPropagation: () => void }) => event.stopPropagation(),
                },
                header,
                body,
                errorBanner,
                footer,
              ),
            ),
            document.body,
          )

    const selectionControl = isConfigurable
      ? // A new session shows ONE chip: the remembered Harness and model
        // configuration. Tapping it opens the dialog, which also switches the
        // Harness and records the choice for the next new session.
        createElement(
          'button',
          {
            ref: triggerRef,
            type: 'button',
            'aria-label': 'Harness and model options',
            'aria-haspopup': 'dialog',
            'aria-expanded': selectionOpen,
            'data-aw-selection': 'draft',
            title: `${draftChipLabel} · ${t('（点击选择 Harness、模型、推理强度与权限）', ' (choose harness, model, effort and permissions)')}`,
            onClick: () => {
              if (selectionOpen) {
                closeSelection()
                return
              }
              openSelection()
            },
            style: {
              ...pillStyle,
              maxWidth: 'min(72vw, 340px)',
              minWidth: 0,
              flex: '0 1 auto',
              border: '0',
              cursor: 'pointer',
              fontFamily: 'inherit',
              fontSize: '12px',
              lineHeight: '20px',
              padding: '0 6px 0 8px',
            },
          },
          createElement('span', { style: { ...labelStyle, fontWeight: 600 } }, draftChipLabel),
          createElement(
            'span',
            {
              'aria-hidden': 'true',
              style: { display: 'inline-flex', alignItems: 'center', flex: 'none', opacity: 0.6, marginLeft: '1px' },
            },
            selectionIcon('M6 9l6 6 6-6', 12),
          ),
        )
      : !hasSelection
        ? null
        : showSelection
          ? createElement(
              'button',
              {
                ref: triggerRef,
                type: 'button',
                'aria-label': 'Model and options',
                'aria-haspopup': 'dialog',
                'aria-expanded': selectionOpen,
                'data-aw-selection': 'true',
                title: `${selectionDescription || t('默认', 'Default')}${t('（点击选择模型、推理强度与权限）', ' (choose model, effort and permissions)')}`,
                onClick: () => {
                  if (selectionOpen) {
                    closeSelection()
                    return
                  }
                  openSelection()
                },
                style: {
                  ...pillStyle,
                  maxWidth: 'min(62vw, 300px)',
                  minWidth: 0,
                  flex: '0 1 auto',
                  border: '0',
                  cursor: 'pointer',
                  fontFamily: 'inherit',
                  fontSize: '12px',
                  lineHeight: '20px',
                  padding: '0 6px',
                },
              },
              createElement('span', { style: { opacity: 0.7, flex: 'none' } }, selectionPrefix),
              createElement('span', { style: { ...labelStyle, fontWeight: 600 } }, selectionLabel || t('默认', 'Default')),
              createElement(
                'span',
                {
                  'aria-hidden': 'true',
                  style: { display: 'inline-flex', alignItems: 'center', flex: 'none', opacity: 0.6, marginLeft: '1px' },
                },
                selectionIcon('M6 9l6 6 6-6', 12),
              ),
            )
          : createElement(
              'span',
              {
                title: `${selectionDescription || t('默认', 'Default')}${t('（该 Harness 不支持在线切换）', ' (this Harness does not support online selection)')}`,
                style: { ...pillStyle, maxWidth: 'min(62vw, 300px)', minWidth: 0, flex: '0 1 auto', padding: '0 6px', opacity: 0.75 },
              },
              createElement('span', { style: { opacity: 0.7, flex: 'none' } }, selectionPrefix),
              createElement('span', { style: labelStyle }, selectionLabel || t('默认', 'Default')),
            )

    return createElement(
      'span',
      { style: { display: 'inline-flex', alignItems: 'center', gap: '6px', minWidth: '0', position: 'relative' } },
      harnessControl,
      selectionControl,
      selectionOverlay,
    )
  }
}

/** Read-only Harness name for the composer dock footer (turn/step row). */
export function createHarnessFooter(
  sessionsService: AwSessionsService,
) {
  return function HarnessFooter(props?: { sessionId?: string }): unknown {
    const state = useSyncExternalStore(harnessTargets.subscribe, harnessTargets.getSnapshot)
    const routeSession = useSyncExternalStore(subscribeActiveSession, getActiveSession)
    const sessionId =
      props !== undefined && typeof props.sessionId === 'string' && props.sessionId !== ''
        ? props.sessionId
        : routeSession
    const readSessionList = (): unknown => sessionsService.list.getSnapshot()
    const sessionList = useSyncExternalStore(
      (onChange: () => void) => sessionsService.list.subscribe(onChange),
      readSessionList,
      readSessionList,
    ) as unknown as {
      byId: Record<string, { blank?: boolean; projectionValues?: Record<string, unknown> }>
    }
    if (sessionId === null || sessionId === undefined) return null
    // A draft keeps its stable id after create_session materialised; the footer
    // still has to show the Harness of the now-real session (old sessions do).
    const targetIdOf = (
      sessionsService as unknown as { sessionTargetId?: (id: string) => string | null }
    ).sessionTargetId
    const isDraftId = sessionId.startsWith('draft:')
    const materializedTarget =
      isDraftId && typeof targetIdOf === 'function' ? targetIdOf.call(sessionsService, sessionId) : null
    if (isDraftId && materializedTarget === null) return null
    const row = sessionList.byId[materializedTarget ?? sessionId] ?? (isDraftId ? sessionList.byId[sessionId] : undefined)
    if (row !== undefined && row.blank === true) return null
    const projection = row?.projectionValues ?? {}
    const harnessId = typeof projection.harnessId === 'string' ? projection.harnessId : ''
    const hostId = typeof projection.hostId === 'string' ? projection.hostId : ''
    const harnessKind = typeof projection.harness === 'string' ? projection.harness : ''
    const selectedOption = state.options.find((candidate) => candidate.key === state.selected)
    const option =
      state.options.find((candidate) => candidate.harnessId === harnessId && candidate.hostId === hostId) ??
      (materializedTarget !== null ? selectedOption : undefined)
    const label =
      option?.harnessLabel ??
      (harnessKind === 'acp' ? 'Claude ACP' : (HARNESS_LABELS[harnessKind] ?? harnessKind))
    if (label === '') return null
    return createElement(
      'span',
      {
        'data-aw-harness-footer': harnessId !== '' ? harnessId : harnessKind,
        title: `${option?.hostLabel ?? ''}${option?.hostLabel ? ' · ' : ''}${label}（本会话的 Harness）`,
        style: {
          display: 'inline-flex',
          alignSelf: 'flex-start',
          alignItems: 'center',
          gap: '4px',
          minWidth: '0',
          maxWidth: '45vw',
          color: 'var(--dsw-alias-label-tertiary, #8a8f98)',
          fontSize: '11px',
          lineHeight: '22px',
          whiteSpace: 'nowrap',
          overflow: 'hidden',
          textOverflow: 'ellipsis',
        },
      },
      createElement('span', { style: { opacity: 0.65, flex: 'none' } }, 'Harness'),
      createElement('span', { style: { overflow: 'hidden', textOverflow: 'ellipsis' } }, label),
    )
  }
}
