import { useEffect, useRef, useState, useSyncExternalStore } from 'react'
import { createElement, type ReactNode } from 'react'
import { t } from '../i18n'
import { askAnswersComplete, buildAskAnswerJson, parseAskQuestions } from '../services/aw-questions'
import { hostDialogButtonStyle } from './host-details'
import type { AwQuestionNoticeView, AwQuestionSheetStore } from './question-types'
import { createSnapshotStore } from '@deepseek-ai/dsh-client-store'
import { createPortal } from 'react-dom'
import { createRoot } from 'react-dom/client'
import { noticeFromAwClient } from '../services/aw-approvals'
import type { AwAskQuestion, AwAskSelection, AwAskSelections } from '../services/aw-questions'
import { getActiveSession, subscribeActiveSession } from '../session-selection'
import type { AwQuestionSheetState } from './question-types'

export function createQuestionSheetStore(): AwQuestionSheetStore {
  const store = createSnapshotStore<AwQuestionSheetState>({ entries: [] })
  const publish = (entries: readonly AwQuestionNoticeView[]): void => {
    store.set({ entries })
  }
  return {
    getSnapshot: () => store.getSnapshot(),
    subscribe: store.subscribe,
    offer(raw: unknown): boolean {
      const notice = noticeFromAwClient(raw as never)
      if (notice.kind.trim().toLowerCase() !== 'question') return false
      const sessionId = notice.sessionId ?? ''
      if (sessionId === '') return false
      const questions = parseAskQuestions(notice.details)
      if (questions.length === 0) return false
      const title =
        notice.title.trim() ||
        questions[0]?.header ||
        questions[0]?.question ||
        t('需要你的确认', 'Your confirmation is needed')
      const entries = store.getSnapshot().entries.filter((entry) => entry.noticeId !== notice.noticeId)
      publish([...entries, { sessionId, noticeId: notice.noticeId, revision: notice.revision, title, questions }])
      return true
    },
    remove(sessionId: string, noticeId: string, revision?: number): void {
      const current = store.getSnapshot().entries
      const entries = current.filter(
        (entry) =>
          entry.sessionId !== sessionId ||
          entry.noticeId !== noticeId ||
          (revision !== undefined && entry.revision > revision),
      )
      if (entries.length !== current.length) publish(entries)
    },
  }
}

/** Bottom sheet that answers one pending question notice at a time. */
export function mountQuestionSheet(
  sheets: AwQuestionSheetStore,
  submit: (notice: AwQuestionNoticeView, responseJson: string) => Promise<void>,
): void {
  if (typeof document === 'undefined') return
  if (document.getElementById('aw-question-sheet') !== null) return
  const container = document.createElement('div')
  container.id = 'aw-question-sheet'
  document.body.appendChild(container)

  const fieldStyle = {
    width: '100%',
    boxSizing: 'border-box',
    marginTop: '6px',
    minHeight: '30px',
    padding: '5px 9px',
    borderRadius: '8px',
    border: '1px solid var(--dsw-alias-border-l3, rgba(0,0,0,.14))',
    background: 'transparent',
    color: 'inherit',
    font: 'inherit',
    fontSize: '12px',
  } as const

  function QuestionSheet(): ReactNode {
    const state = useSyncExternalStore(sheets.subscribe, sheets.getSnapshot)
    const activeSession = useSyncExternalStore(subscribeActiveSession, getActiveSession)
    // One card at a time: the newest question notice of the active session.
    // Older notices stay queued in the store and surface after this one closes.
    const entry = state.entries.filter((candidate) => candidate.sessionId === activeSession).at(-1)
    const noticeKey = entry === undefined ? '' : `${entry.noticeId}:${entry.revision}`
    const [selections, setSelections] = useState<AwAskSelections>({})
    const [error, setError] = useState<string | null>(null)
    const [pending, setPending] = useState(false)
    useEffect(() => {
      setSelections({})
      setError(null)
      setPending(false)
    }, [noticeKey])
    if (entry === undefined) return null

    const update = (questionId: string, next: AwAskSelection): void => {
      setSelections((current) => ({ ...current, [questionId]: next }))
    }

    const renderQuestion = (question: AwAskQuestion): ReactNode => {
      const selection = selections[question.id] ?? { selected: [], custom: '' }
      const toggle = (label: string): void => {
        if (pending) return
        if (question.multiSelect) {
          const selected = selection.selected.includes(label)
            ? selection.selected.filter((value) => value !== label)
            : [...selection.selected, label]
          update(question.id, { ...selection, selected })
          return
        }
        update(question.id, { ...selection, selected: selection.selected.includes(label) ? [] : [label] })
      }
      const rows: ReactNode[] = [
        question.header === ''
          ? null
          : createElement(
              'div',
              {
                'data-aw-question-header': question.id,
                style: {
                  fontSize: '10px',
                  letterSpacing: '0.06em',
                  textTransform: 'uppercase',
                  opacity: 0.6,
                  marginBottom: '2px',
                },
              },
              question.header,
            ),
        createElement('div', { style: { fontSize: '13px', fontWeight: 600, lineHeight: '18px' } }, question.question),
        question.detail === ''
          ? null
          : createElement(
              'div',
              { style: { fontSize: '11px', opacity: 0.65, lineHeight: '16px', marginTop: '2px' } },
              question.detail,
            ),
      ]
      for (const option of question.options) {
        const checked = selection.selected.includes(option.label)
        rows.push(
          createElement(
            'label',
            {
              key: option.label,
              'data-aw-question-option': option.label,
              style: {
                display: 'flex',
                alignItems: 'flex-start',
                gap: '8px',
                marginTop: '6px',
                padding: '6px 9px',
                borderRadius: '9px',
                cursor: pending ? 'default' : 'pointer',
                border: `1px solid ${
                  checked
                    ? 'var(--dsw-alias-state-business-primary, #2f6fed)'
                    : 'var(--dsw-alias-border-l1, rgba(0,0,0,.10))'
                }`,
                background: checked ? 'var(--dsw-alias-interactive-bg-hover, rgba(47,111,237,.10))' : 'transparent',
              },
            },
            createElement('input', {
              type: question.multiSelect ? 'checkbox' : 'radio',
              name: `aw-question-${entry.noticeId}-${question.id}`,
              checked,
              disabled: pending,
              onChange: () => toggle(option.label),
              style: { marginTop: '2px', flex: 'none' },
            }),
            createElement(
              'span',
              { style: { minWidth: 0 } },
              createElement('span', { style: { display: 'block', fontSize: '12px' } }, option.label),
              option.description === ''
                ? null
                : createElement('span', { style: { display: 'block', fontSize: '11px', opacity: 0.6 } }, option.description),
            ),
          ),
        )
      }
      const wantsCustom = question.options.length === 0 || question.origin === 'dsh'
      if (wantsCustom) {
        const common = {
          value: selection.custom,
          disabled: pending,
          placeholder: question.options.length === 0
            ? t('输入答案', 'Type your answer')
            : t('其他（可选）', 'Other (optional)'),
          'data-aw-question-custom': question.id,
          style: fieldStyle,
        }
        rows.push(
          question.multiline
            ? createElement('textarea', {
                ...common,
                rows: 2,
                onChange: (event: { target: { value: string } }) =>
                  update(question.id, { ...selection, custom: event.target.value }),
              })
            : createElement('input', {
                ...common,
                type: 'text',
                onChange: (event: { target: { value: string } }) =>
                  update(question.id, { ...selection, custom: event.target.value }),
              }),
        )
      }
      return createElement(
        'div',
        { key: question.id, 'data-aw-question': question.id, style: { padding: '10px 0 4px' } },
        ...rows,
      )
    }

    const complete = askAnswersComplete(entry.questions, selections)
    const submitNow = (): void => {
      if (pending) return
      setPending(true)
      setError(null)
      void submit(entry, buildAskAnswerJson(entry.questions, selections))
        .then(() => {
          // The decision is on the wire; queue the next notice immediately and
          // let the notice_resolved event clean up a duplicate id if it comes.
          sheets.remove(entry.sessionId, entry.noticeId, entry.revision)
        })
        .catch((cause: unknown) => {
          const message = cause instanceof Error && cause.message !== '' ? cause.message : String(cause)
          setError(message || t('提交失败，请重试。', 'Could not submit; please try again.'))
        })
        .finally(() => setPending(false))
    }

    const sheet = createElement(
      'div',
      {
        'data-aw-question-sheet-overlay': 'true',
        style: {
          position: 'fixed',
          left: 0,
          right: 0,
          bottom: 0,
          zIndex: 200,
          display: 'flex',
          justifyContent: 'center',
          pointerEvents: 'none',
        },
      },
      createElement(
        'div',
        {
          role: 'dialog',
          'aria-label': entry.title,
          'data-aw-question-sheet': entry.noticeId,
          style: {
            pointerEvents: 'auto',
            width: '100%',
            maxWidth: '560px',
            maxHeight: 'min(72vh, 560px)',
            boxSizing: 'border-box',
            display: 'flex',
            flexDirection: 'column',
            borderRadius: '16px 16px 0 0',
            background: 'var(--dsw-alias-bg-layer-1, #fff)',
            color: 'var(--dsw-alias-label-primary, #1d1d1f)',
            border: '1px solid var(--dsw-alias-border-l1, rgba(0,0,0,.08))',
            borderBottom: '0',
            boxShadow: '0 -12px 40px rgba(0,0,0,.22)',
            paddingBottom: 'env(safe-area-inset-bottom)',
          },
        },
        createElement(
          'div',
          { style: { display: 'flex', alignItems: 'center', gap: '8px', padding: '12px 16px 4px' } },
          createElement(
            'span',
            { style: { width: '7px', height: '7px', borderRadius: '4px', flex: 'none', background: 'var(--dsw-alias-state-business-primary, #2f6fed)' } },
          ),
          createElement('span', { style: { fontSize: '14px', fontWeight: 650, flex: 1, minWidth: 0 } }, entry.title),
        ),
        createElement(
          'div',
          { style: { overflowY: 'auto', flex: 1, minHeight: 0, padding: '0 16px 4px' } },
          ...entry.questions.map((question) => renderQuestion(question)),
        ),
        error === null
          ? null
          : createElement(
              'div',
              {
                role: 'alert',
                'data-aw-question-error': 'true',
                style: { padding: '4px 16px', fontSize: '11px', color: 'var(--dsw-alias-state-error-primary, #d33)' },
              },
              error,
            ),
        complete
          ? null
          : createElement(
              'div',
              { style: { padding: '4px 16px 0', fontSize: '11px', opacity: 0.6 } },
              t('请回答每个问题后再提交。', 'Answer every question to submit.'),
            ),
        createElement(
          'div',
          { style: { display: 'flex', justifyContent: 'flex-end', gap: '8px', padding: '8px 16px 14px' } },
          createElement(
            'button',
            {
              type: 'button',
              'data-aw-question-submit': 'true',
              disabled: pending || !complete,
              onClick: submitNow,
              style: {
                ...hostDialogButtonStyle,
                height: '32px',
                padding: '0 16px',
                fontSize: '13px',
                background:
                  complete && !pending
                    ? 'var(--dsw-alias-state-business-primary, #2f6fed)'
                    : 'var(--dsw-alias-interactive-bg-hover, rgba(38,49,72,.06))',
                color: complete && !pending ? '#fff' : 'inherit',
                opacity: pending ? 0.7 : 1,
              },
            },
            pending ? t('提交中…', 'Submitting…') : t('提交', 'Submit'),
          ),
        ),
      ),
    )
    return createPortal(sheet, document.body)
  }

  createRoot(container).render(createElement(QuestionSheet as never))
}

/** Host list mounted above the sidebar's Workspaces section. */
