// Pure tests for the DSH question-notice helpers: parsing the adapter payload
// and encoding the sheet answer as the decision `responseJson`.
//
// The encoding is a shared contract with the connector's DSH adapter (see
// /tmp/dsh-question-spec.md), so these assertions are deliberately explicit:
//   { "<question id>": "<label>" | ["<label>", ...], "custom:<id>?": "<text>" }

import { describe, expect, it } from "vitest";
import {
  askAnswersComplete,
  buildAskAnswerJson,
  hasAnswerableQuestions,
  parseAskQuestions,
  parseNoticeDetails,
  type AwAskSelections,
} from "./aw-questions";

const DSH_DETAILS = {
  source: "dsh",
  eventId: "evt-7",
  questions: [
    {
      id: "scope",
      header: "确认清理范围",
      question: "要清理哪些目录？",
      detail: "只会删除构建产物。",
      options: [
        { label: "全部", description: "dist 与缓存" },
        { label: "仅缓存" },
      ],
    },
    {
      id: "extra",
      question: "还要清理 Docker 吗？",
      options: [{ label: "是" }, { label: "否" }],
      multiSelect: true,
    },
  ],
};

describe("aw-questions: notice details", () => {
  it("parses details JSON and degrades to an empty object", () => {
    expect(parseNoticeDetails("")).toEqual({});
    expect(parseNoticeDetails("not json")).toEqual({});
    expect(parseNoticeDetails("[1,2]")).toEqual({});
    expect(parseNoticeDetails(JSON.stringify({ source: "dsh" }))).toEqual({ source: "dsh" });
  });

  it("parses DSH questions with headers, details, options and multi-select", () => {
    const questions = parseAskQuestions(DSH_DETAILS);
    expect(questions).toHaveLength(2);
    expect(questions[0]).toMatchObject({
      id: "scope",
      header: "确认清理范围",
      question: "要清理哪些目录？",
      detail: "只会删除构建产物。",
      multiSelect: false,
      origin: "dsh",
    });
    expect(questions[0]?.options).toEqual([
      { label: "全部", description: "dist 与缓存" },
      { label: "仅缓存", description: "" },
    ]);
    expect(questions[1]).toMatchObject({ id: "extra", multiSelect: true });
  });

  it("drops anonymous or duplicate questions that could not be answered safely", () => {
    const questions = parseAskQuestions({
      questions: [
        { question: "no id" },
        { id: "dup", question: "first" },
        { id: "dup", question: "second" },
      ],
    });
    expect(questions.map((question) => question.id)).toEqual(["dup"]);
    expect(questions[0]?.question).toBe("first");
  });

  it("falls back to codex-style fields when details.questions is absent", () => {
    const questions = parseAskQuestions({
      fields: [
        { name: "path", label: "路径", type: "input" },
        { name: "mode", label: "模式", type: "select", options: ["fast", "safe"] },
        { name: "notes", label: "备注", type: "textarea" },
      ],
    });
    expect(questions).toHaveLength(3);
    expect(questions[0]).toMatchObject({ id: "path", question: "路径", origin: "field", options: [] });
    expect(questions[1]?.options.map((option) => option.label)).toEqual(["fast", "safe"]);
    expect(questions[2]).toMatchObject({ id: "notes", multiline: true });
  });

  it("reports whether a notice carries answerable questions", () => {
    expect(hasAnswerableQuestions(DSH_DETAILS)).toBe(true);
    expect(hasAnswerableQuestions({ source: "dsh", questions: [] })).toBe(false);
    expect(hasAnswerableQuestions({})).toBe(false);
  });
});

describe("aw-questions: answer encoding", () => {
  const questions = parseAskQuestions(DSH_DETAILS);
  const selections: AwAskSelections = {
    scope: { selected: ["仅缓存"], custom: "" },
    extra: { selected: ["是", "否"], custom: "" },
  };

  it("encodes single select as a label and multi select as a label array", () => {
    expect(JSON.parse(buildAskAnswerJson(questions, selections))).toEqual({
      scope: "仅缓存",
      extra: ["是", "否"],
    });
  });

  it("sends single-select free text as custom:<id> only, like DSH does", () => {
    const withCustom: AwAskSelections = {
      scope: { selected: ["仅缓存"], custom: "  /tmp  " },
      extra: { selected: [], custom: "不清理" },
    };
    expect(JSON.parse(buildAskAnswerJson(questions, withCustom))).toEqual({
      "custom:scope": "/tmp",
      "custom:extra": "不清理",
    });
  });

  it("keeps a multi-select selection next to its free text", () => {
    const withCustom: AwAskSelections = {
      scope: { selected: ["全部"], custom: "" },
      extra: { selected: ["是"], custom: "还有别的" },
    };
    expect(JSON.parse(buildAskAnswerJson(questions, withCustom))).toEqual({
      scope: "全部",
      extra: ["是"],
      "custom:extra": "还有别的",
    });
  });

  it("encodes codex-style fields as plain name/value pairs", () => {
    const fieldQuestions = parseAskQuestions({
      fields: [
        { name: "path", label: "路径", type: "input" },
        { name: "mode", label: "模式", type: "select", options: ["fast", "safe"] },
      ],
    });
    expect(
      JSON.parse(
        buildAskAnswerJson(fieldQuestions, {
          path: { selected: [], custom: "/work" },
          mode: { selected: ["safe"], custom: "" },
        }),
      ),
    ).toEqual({ path: "/work", mode: "safe" });
  });

  it("requires every question to be answered before submit", () => {
    expect(askAnswersComplete(questions, selections)).toBe(true);
    expect(askAnswersComplete(questions, { scope: { selected: ["全部"], custom: "" } })).toBe(false);
    expect(
      askAnswersComplete(questions, {
        scope: { selected: [], custom: "  " },
        extra: { selected: ["否"], custom: "" },
      }),
    ).toBe(false);
    expect(askAnswersComplete([], {})).toBe(false);
  });
});
