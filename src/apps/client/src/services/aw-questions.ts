// DSH `ask_user_question` notices: the question payload + answer encoding.
//
// A `kind=question` notice opened by the connector's DSH adapter carries the
// DSH `user-questions/request` payload in `details`:
//
//   details: {
//     source: "dsh",
//     eventId: "<waterfall id>",
//     questions: [{
//       id: "scope", header?: "确认清理范围", question: "...", detail?: "...",
//       options: [{ label: "...", description?: "..." }], multiSelect?: false,
//     }],
//   }
//
// The user's answer travels back as the notice decision's `responseJson`. The
// connector adapter validates and forwards it to DSH, so the encoding is a
// shared contract (see /tmp/dsh-question-spec.md):
//
//   { "<question id>": "<option label>" | ["<label>", "<label>", ...],
//     "custom:<question id>"?: "<free text>" }
//
// Pure module: no React, no DOM. The sheet UI (aw-services.client.ts) renders
// the models and calls `buildAskAnswerJson` on submit.
//
// Codex-style notices carry `details.fields` instead (`{name,label,type,
// options,required}`); those are normalized into the same renderable question
// model and encoded as `{ "<field name>": "<value>" }` (no `custom:` prefix,
// because that adapter does not define the DSH convention).

import { parseNoticeQuestionFields } from "./aw-approvals";

/** One selectable option of an answerable question. */
export interface AwAskOption {
  readonly label: string;
  readonly description: string;
}

/** One answerable question of a `kind=question` notice. */
export interface AwAskQuestion {
  readonly id: string;
  /** Short heading shown above the question (may be empty). */
  readonly header: string;
  readonly question: string;
  /** Extra explanation from the question payload (may be empty). */
  readonly detail: string;
  readonly options: readonly AwAskOption[];
  readonly multiSelect: boolean;
  /** Free-text input is multiline (codex-style `textarea` field). */
  readonly multiline: boolean;
  /** `dsh` = details.questions; `field` = codex-style details.fields. */
  readonly origin: "dsh" | "field";
}

/** In-progress selection of one question in the sheet. */
export interface AwAskSelection {
  readonly selected: readonly string[];
  readonly custom: string;
}

/** Selections keyed by question id. */
export type AwAskSelections = Readonly<Record<string, AwAskSelection>>;

export const EMPTY_AW_ASK_SELECTION: AwAskSelection = { selected: [], custom: "" };

function asRecord(value: unknown): Record<string, unknown> | null {
  if (value === null || typeof value !== "object" || Array.isArray(value)) return null;
  return value as Record<string, unknown>;
}

function trim(value: unknown): string {
  return typeof value === "string" ? value.trim() : "";
}

/**
 * Parse the `details_json` text of a folded notice row.
 * Malformed or empty JSON degrades to `{}` (never throws).
 * @param json - raw details JSON text from the timeline row.
 * @returns the details object (empty when absent/malformed).
 */
export function parseNoticeDetails(json: string): Record<string, unknown> {
  if (json === "") return {};
  try {
    return asRecord(JSON.parse(json) as unknown) ?? {};
  } catch {
    return {};
  }
}

/**
 * Parse the answerable questions of a `kind=question` notice.
 *
 * `details.questions` (DSH shape) wins; when it is absent, codex-style
 * `details.fields` is adapted so older adapters still render a form. Entries
 * without a stable id are dropped: the connector validates ids against the
 * request, so an anonymous question can never be answered safely.
 * @param details - notice details object.
 * @returns renderable questions in payload order.
 */
export function parseAskQuestions(details: Record<string, unknown>): AwAskQuestion[] {
  const questions: AwAskQuestion[] = [];
  const seen = new Set<string>();
  if (Array.isArray(details.questions)) {
    for (const entry of details.questions) {
      const record = asRecord(entry);
      if (record === null) continue;
      const id = trim(record.id) || trim(record.name) || trim(record.key);
      if (id === "" || seen.has(id)) continue;
      const options: AwAskOption[] = [];
      const rawOptions = Array.isArray(record.options) ? record.options : [];
      for (const rawOption of rawOptions) {
        if (typeof rawOption === "string") {
          const label = rawOption.trim();
          if (label !== "") options.push({ label, description: "" });
          continue;
        }
        const option = asRecord(rawOption);
        if (option === null) continue;
        const label = trim(option.label) || trim(option.value) || trim(option.id);
        if (label === "") continue;
        options.push({ label, description: trim(option.description) });
      }
      const declared = trim(record.type).toLowerCase();
      seen.add(id);
      questions.push({
        id,
        header: trim(record.header),
        question:
          trim(record.question) ||
          trim(record.prompt) ||
          trim(record.text) ||
          trim(record.label) ||
          trim(record.header) ||
          id,
        detail: trim(record.detail) || trim(record.description),
        options,
        multiSelect:
          record.multiSelect === true ||
          record.multi_select === true ||
          record.multiple === true ||
          declared === "multi_select" ||
          declared === "multi-select",
        multiline: false,
        origin: "dsh",
      });
    }
    return questions;
  }
  if (!Array.isArray(details.fields) && asRecord(details.fields) === null) return questions;
  for (const field of parseNoticeQuestionFields(details)) {
    if (field.name === "" || seen.has(field.name)) continue;
    seen.add(field.name);
    questions.push({
      id: field.name,
      header: "",
      question: field.label || field.name,
      detail: "",
      options: field.options.map((label) => ({ label, description: "" })),
      multiSelect: false,
      multiline: field.type === "textarea",
      origin: "field",
    });
  }
  return questions;
}

/**
 * @param selections - sheet state.
 * @param question - one question.
 * @returns the effective answer value ("" while unanswered).
 */
function answerValue(question: AwAskQuestion, selections: AwAskSelections): string {
  const selection = selections[question.id] ?? EMPTY_AW_ASK_SELECTION;
  if (selection.custom.trim() !== "") return selection.custom.trim();
  return (selection.selected.find((label) => label !== "") ?? "").trim();
}

/**
 * @param questions - rendered questions.
 * @param selections - sheet state.
 * @returns every question has a non-empty selection or custom text.
 */
export function askAnswersComplete(questions: readonly AwAskQuestion[], selections: AwAskSelections): boolean {
  if (questions.length === 0) return false;
  return questions.every((question) => answerValue(question, selections) !== "");
}

/**
 * Encode the sheet answer as the decision `responseJson`.
 *
 * Exact contract (shared with the connector's DSH adapter):
 * - DSH question, single select: `answer[id] = "<label>"`.
 * - DSH question, multi select: `answer[id] = ["<label>", ...]`.
 * - DSH free text: `answer["custom:<id>"] = "<text>"`. A single-select answer
 *   with free text sends only `custom:<id>` (DSH itself yields the selected
 *   label for the typed answer); a multi-select keeps both, like DSH does.
 * - Codex-style field: `answer[<field name>] = "<value>"`.
 * @param questions - rendered questions.
 * @param selections - sheet state.
 * @returns JSON text for `decideNotice(..., responseJson)`.
 */
export function buildAskAnswerJson(questions: readonly AwAskQuestion[], selections: AwAskSelections): string {
  const answer: Record<string, unknown> = {};
  for (const question of questions) {
    const selection = selections[question.id] ?? EMPTY_AW_ASK_SELECTION;
    const selected = selection.selected.filter((label) => label !== "");
    const custom = selection.custom.trim();
    if (question.origin === "field") {
      const value = question.options.length > 0 ? (selected[0] ?? custom) : custom;
      if (value !== "") answer[question.id] = value;
      continue;
    }
    if (selected.length > 0 && (question.multiSelect || custom === "")) {
      if (question.multiSelect) answer[question.id] = [...selected];
      else answer[question.id] = selected[0]!;
    }
    if (custom !== "") answer[`custom:${question.id}`] = custom;
  }
  return JSON.stringify(answer);
}

/**
 * @param details - notice details object.
 * @returns whether a `kind=question` notice can be answered by the AW sheet.
 */
export function hasAnswerableQuestions(details: Record<string, unknown>): boolean {
  return parseAskQuestions(details).length > 0;
}
