// Golden + invariant tests for the ViewModel -> DSH window mapping.
//
// The fixtures come from client-core's shared v2 builders and are folded with
// the real `foldSession`, so the inputs are the same ViewModels the app will
// receive. The golden assertions are inline (no .snap file) on purpose: the
// mapping is version-fixed against the vendored DSH grammar, so a diff here is
// an explicit DSH upgrade decision, not an incidental snapshot refresh.

import { create } from "@bufbuild/protobuf";
import {
  AssetRefSchema,
  ContentBlockSchema,
  ConversationEventSchema,
  EventBodySchema,
  ImageBlockSchema,
  TextBlockSchema,
  UserMessageSchema,
} from "@waystation/protocol-bindings/v2/conversation";
import { describe, expect, it } from "vitest";
import { foldSession } from "../../../../packages/client-core/src/v2/fold";
import * as fx from "../../../../packages/client-core/src/v2/testFixtures";
import { emptySessionViewModel } from "../../../../packages/client-core/src/v2/types";
import {
  DSH_BOUNDARY_SEQ_OFFSETS,
  DSH_MAPPING_REVISION,
  mappingCoverage,
  toDshEventWindow,
} from "./events";
import {
  DSH_SUPPORTED_CANONICAL_TYPES,
  DSH_VENDOR_VERSION,
  type DshSessionEvent,
  type DshSessionEventWindow,
  type DshStepStartEvent,
  type DshTurnEndEvent,
  type DshTurnStartEvent,
  type DshUserMessageEvent,
} from "./types";

const OFF = DSH_BOUNDARY_SEQ_OFFSETS;

function collect(window: DshSessionEventWindow): DshSessionEvent[] {
  return window.entries.map((entry) => entry.event);
}

function typesOf(window: DshSessionEventWindow): string[] {
  return collect(window).map((event) => event.type);
}

/**
 * Assert the DSH grammar invariants the stock ui-chat match helpers rely on:
 * contiguous ordered seqs, positive times, correct turn/step nesting and the
 * required `surfaceOp`/payload markers on surface events.
 */
function expectValidDshGrammar(window: DshSessionEventWindow): void {
  const events = collect(window);
  expect(events.length).toBeGreaterThan(0);

  let lastSeq = Number.NEGATIVE_INFINITY;
  let openTurn: number | null = null;
  let openStep: number | null = null;
  let lastStep = 0;
  const openCalls = new Set<string>();

  for (const event of events) {
    expect(Number.isFinite(event.seq)).toBe(true);
    expect(event.seq).toBeGreaterThan(lastSeq);
    lastSeq = event.seq;
    expect(event.time).toBeGreaterThan(0);
    expect(DSH_SUPPORTED_CANONICAL_TYPES).toContain(event.type);

    switch (event.type) {
      case "turn/start":
        expect(openTurn).toBeNull();
        openTurn = event.data.turn;
        openStep = null;
        lastStep = 0;
        break;
      case "turn/end":
        expect(event.data.turn).toBe(openTurn);
        expect(openStep).toBeNull();
        openTurn = null;
        break;
      case "step/start":
        expect(event.data.turn).toBe(openTurn);
        expect(openStep).toBeNull();
        expect(event.data.step).toBeGreaterThan(lastStep);
        lastStep = event.data.step;
        openStep = event.data.step;
        break;
      case "step/end":
        expect(event.data.turn).toBe(openTurn);
        expect(event.data.step).toBe(openStep);
        openStep = null;
        break;
      case "user/message":
        expect(openTurn).not.toBeNull();
        expect(event.surfaceOp).toBe("append");
        expect(event.data.role).toBe("user");
        expect(event.data.source.kind).toBe("user");
        break;
      case "assistant/message":
        expect(event.data.turn).toBe(openTurn);
        expect(event.data.step).toBe(openStep);
        expect(event.surfaceOp).toBe("append");
        expect(Array.isArray(event.data.stream)).toBe(true);
        expect(event.data.stream).toHaveLength(0);
        for (const block of event.data.message.content) {
          expect(["text", "reasoning"]).toContain(block.type);
        }
        break;
      case "tool/call":
        expect(event.data.turn).toBe(openTurn);
        expect(event.data.step).toBe(openStep);
        openCalls.add(event.data.callId);
        break;
      case "tool/result":
        expect(event.data.turn).toBe(openTurn);
        expect(event.data.step).toBe(openStep);
        expect(event.surfaceOp).toBe("append");
        expect(event.data.message.source.kind).toBe("tool");
        expect(openCalls.has(event.data.message.source.callId)).toBe(true);
        break;
    }
  }
}

/** One turn covering user + assistant text + tool call/result + boundaries. */
function goldenEvents() {
  return [
    fx.turnStartEvent(1, 1, { turnId: "t1" }),
    fx.userMessageEvent(2, "hello", { turnId: "t1", rpcId: "rpc-1" }),
    fx.stepStartEvent(3, 1, 1, { turnId: "t1", stepId: "s1" }),
    fx.assistantMessageEvent(4, "answer", { turnId: "t1", stepId: "s1", messageId: "m1" }),
    fx.toolCallEvent(5, "call-1", "read_file", { turnId: "t1", stepId: "s1" }),
    fx.toolResultEvent(6, "call-1", { turnId: "t1", stepId: "s1", text: "ok" }),
    fx.stepEndEvent(7, 1, 1, { turnId: "t1", stepId: "s1" }),
    fx.turnEndEvent(8, 1, "completed", { turnId: "t1" }),
  ];
}

describe("toDshEventWindow: golden window", () => {
  it("maps one closed turn to the exact DSH event sequence", () => {
    const window = toDshEventWindow(foldSession(goldenEvents()));

    expect(collect(window)).toEqual([
      { type: "turn/start", seq: 1 + OFF.turnStart, time: fx.TEST_TS_BASE + 1, data: { turn: 1 } },
      {
        type: "user/message",
        seq: 2,
        time: fx.TEST_TS_BASE + 2,
        surfaceOp: "append",
        data: {
          id: "user:rpc-1",
          role: "user",
          content: [{ type: "text", text: "hello" }],
          source: { kind: "user", rpcId: "rpc-1" },
        },
      },
      { type: "step/start", seq: 3 + OFF.stepStart, time: fx.TEST_TS_BASE + 3, data: { turn: 1, step: 1 } },
      {
        type: "assistant/message",
        seq: 4,
        time: fx.TEST_TS_BASE + 4,
        surfaceOp: "append",
        data: {
          turn: 1,
          step: 1,
          message: {
            id: "m1",
            role: "assistant",
            content: [{ type: "text", text: "answer" }],
            source: { provider: "", model: "" },
          },
          stream: [],
        },
      },
      {
        type: "tool/call",
        seq: 5,
        time: fx.TEST_TS_BASE + 5,
        data: { turn: 1, step: 1, callId: "call-1", name: "read_file", arguments: "{}" },
      },
      {
        type: "tool/result",
        seq: 6,
        time: fx.TEST_TS_BASE + 6,
        surfaceOp: "append",
        data: {
          turn: 1,
          step: 1,
          message: {
            role: "tool",
            source: { kind: "tool", callId: "call-1" },
            content: [{ type: "text", text: "ok" }],
            isError: false,
          },
        },
      },
      { type: "step/end", seq: 7 + OFF.stepEnd, time: fx.TEST_TS_BASE + 7, data: { turn: 1, step: 1 } },
      {
        type: "turn/end",
        seq: 8 + OFF.turnEnd,
        time: fx.TEST_TS_BASE + 8,
        data: { turn: 1, reason: { kind: "completed" } },
      },
    ]);
    expectValidDshGrammar(window);
  });

  it("returns a replace-style window whose change carries the same entries", () => {
    const window = toDshEventWindow(foldSession(goldenEvents()), { hasMore: false });

    expect(window.change.kind).toBe("replace");
    expect(window.change.entries).toBe(window.entries);
    expect(window.hasMore).toBe(false);
    expect(window.revision).toBe(8);
  });
});

describe("toDshEventWindow: multi-turn and multi-step", () => {
  const events = [
    fx.turnStartEvent(1, 1, { turnId: "t1" }),
    fx.userMessageEvent(2, "q1", { turnId: "t1", rpcId: "rpc-1" }),
    fx.stepStartEvent(3, 1, 1, { turnId: "t1", stepId: "s1" }),
    fx.assistantMessageEvent(4, "a1", { turnId: "t1", stepId: "s1", messageId: "m1" }),
    fx.stepEndEvent(5, 1, 1, { turnId: "t1", stepId: "s1" }),
    fx.stepStartEvent(6, 1, 2, { turnId: "t1", stepId: "s2" }),
    fx.toolCallEvent(7, "call-1", "bash", { turnId: "t1", stepId: "s2" }),
    fx.toolResultEvent(8, "call-1", { turnId: "t1", stepId: "s2", text: "done" }),
    fx.assistantMessageEvent(9, "a2", { turnId: "t1", stepId: "s2", messageId: "m2" }),
    fx.stepEndEvent(10, 1, 2, { turnId: "t1", stepId: "s2" }),
    fx.turnEndEvent(11, 1, "completed", { turnId: "t1" }),
    fx.turnStartEvent(12, 2, { turnId: "t2" }),
    fx.userMessageEvent(13, "q2", { turnId: "t2", rpcId: "rpc-2" }),
    fx.stepStartEvent(14, 2, 1, { turnId: "t2", stepId: "s3" }),
    fx.assistantMessageEvent(15, "a3", { turnId: "t2", stepId: "s3", messageId: "m3" }),
    fx.stepEndEvent(16, 2, 1, { turnId: "t2", stepId: "s3" }),
    fx.turnEndEvent(17, 2, "completed", { turnId: "t2" }),
  ];

  it("keeps turns and their steps in canonical order", () => {
    const window = toDshEventWindow(foldSession(events));

    expect(typesOf(window)).toEqual([
      "turn/start",
      "user/message",
      "step/start",
      "assistant/message",
      "step/end",
      "step/start",
      "tool/call",
      "tool/result",
      "assistant/message",
      "step/end",
      "turn/end",
      "turn/start",
      "user/message",
      "step/start",
      "assistant/message",
      "step/end",
      "turn/end",
    ]);
    const mapped = collect(window);
    const turnStarts = mapped.filter((event): event is DshTurnStartEvent => event.type === "turn/start");
    const stepStarts = mapped.filter((event): event is DshStepStartEvent => event.type === "step/start");
    expect(turnStarts.map((event) => event.data.turn)).toEqual([1, 2]);
    expect(stepStarts.map((event) => [event.data.turn, event.data.step])).toEqual([
      [1, 1],
      [1, 2],
      [2, 1],
    ]);
    expectValidDshGrammar(window);
  });
});

describe("toDshEventWindow: durable rpc-id collision (production regression)", () => {
  // Session 00182c09: a connector bug reused one rpc id for two real sends. The
  // fold used to drop turn B's durable user/message, so the DSH window showed
  // the answer with no question. Both questions must render, each before its
  // own turn's answer.
  const collisionEvents = [
    fx.turnStartEvent(1, 1, { turnId: "t1" }),
    fx.userMessageEvent(2, "which model?", { turnId: "t1", rpcId: "rpc-collision" }),
    fx.stepStartEvent(3, 1, 1, { turnId: "t1", stepId: "s1" }),
    fx.assistantMessageEvent(4, "model A", { turnId: "t1", stepId: "s1", messageId: "m1" }),
    fx.stepEndEvent(5, 1, 1, { turnId: "t1", stepId: "s1" }),
    fx.turnEndEvent(6, 1, "completed", { turnId: "t1" }),
    fx.turnStartEvent(7, 2, { turnId: "t2" }),
    fx.userMessageEvent(8, "make the dialog opaque", { turnId: "t2", rpcId: "rpc-collision" }),
    fx.stepStartEvent(9, 2, 1, { turnId: "t2", stepId: "s2" }),
    fx.assistantMessageEvent(10, "done", { turnId: "t2", stepId: "s2", messageId: "m2" }),
    fx.stepEndEvent(11, 2, 1, { turnId: "t2", stepId: "s2" }),
    fx.turnEndEvent(12, 2, "completed", { turnId: "t2" }),
  ];

  it("keeps both durable user/message events and orders each question before its answer", () => {
    const window = toDshEventWindow(foldSession(collisionEvents));
    const events = collect(window);

    const userEvents = events.filter((event): event is DshUserMessageEvent => event.type === "user/message");
    expect(userEvents).toHaveLength(2);
    expect(userEvents.map((event) => event.data.content)).toEqual([
      [{ type: "text", text: "which model?" }],
      [{ type: "text", text: "make the dialog opaque" }],
    ]);
    expect(userEvents.map((event) => event.data.source.rpcId)).toEqual([
      "rpc-collision",
      "rpc-collision",
    ]);
    // DSH keys input-message contexts by data.id; shared ids would collapse the
    // two questions into one rendered bubble even though both are in the window.
    expect(userEvents[0]!.data.id).not.toBe("");
    expect(userEvents[1]!.data.id).not.toBe("");
    expect(userEvents[0]!.data.id).not.toBe(userEvents[1]!.data.id);

    for (const turnNumber of [1, 2]) {
      const turnStart = events.findIndex(
        (event) => event.type === "turn/start" && event.data.turn === turnNumber,
      );
      const turnEnd = events.findIndex(
        (event) => event.type === "turn/end" && event.data.turn === turnNumber,
      );
      expect(turnStart).toBeGreaterThanOrEqual(0);
      expect(turnEnd).toBeGreaterThan(turnStart);
      const inTurn = events.slice(turnStart, turnEnd + 1);
      const userIndex = inTurn.findIndex((event) => event.type === "user/message");
      const assistantIndex = inTurn.findIndex((event) => event.type === "assistant/message");
      expect(userIndex).toBeGreaterThan(-1);
      expect(assistantIndex).toBeGreaterThan(-1);
      expect(userIndex).toBeLessThan(assistantIndex);
    }
    expectValidDshGrammar(window);
  });
});

describe("toDshEventWindow: streaming", () => {
  it("emits accumulated delta text and leaves the running step/turn open", () => {
    const vm = foldSession([
      fx.turnStartEvent(1, 1, { turnId: "t1" }),
      fx.assistantDeltaEvent(2, "hel", { turnId: "t1", messageId: "m1" }),
      fx.assistantDeltaEvent(3, "lo", { turnId: "t1", messageId: "m1" }),
    ]);
    expect(vm.turns[0]!.assistantMessages[0]!.status).toBe("streaming");

    const window = toDshEventWindow(vm);
    expect(typesOf(window)).toEqual(["turn/start", "step/start", "assistant/message"]);
    const assistant = collect(window)[2]!;
    expect(assistant.type).toBe("assistant/message");
    if (assistant.type !== "assistant/message") throw new Error("unreachable");
    expect(assistant.data.message.content).toEqual([{ type: "text", text: "hello" }]);
    expect(assistant.data.stream).toEqual([]);
    expectValidDshGrammar(window);
  });

  it("keeps a settled streamed reply in the turn's last step so the fold shows it", () => {
    // DSH only unfurls a completed turn's reply when its last step owns the
    // assistant content (no tool-call block). A reply whose deltas arrived
    // without coordinates but settled in the final step must not be re-anchored
    // into the preceding tool step.
    const vm = foldSession([
      fx.turnStartEvent(1, 1, { turnId: "t1" }),
      fx.stepStartEvent(2, 1, 1, { turnId: "t1", stepId: "s1" }),
      fx.toolCallEvent(3, "call-1", "bash", { turnId: "t1", stepId: "s1" }),
      fx.assistantDeltaEvent(4, "answer", { messageId: "m1" }),
      fx.stepEndEvent(5, 1, 1, { turnId: "t1", stepId: "s1" }),
      fx.stepStartEvent(6, 1, 2, { turnId: "t1", stepId: "s2" }),
      fx.assistantMessageEvent(7, "thinking", { turnId: "t1", stepId: "s2", messageId: "m2" }),
      fx.assistantMessageEvent(8, "answer", { turnId: "t1", stepId: "s2", messageId: "m1" }),
      fx.stepEndEvent(9, 1, 2, { turnId: "t1", stepId: "s2" }),
      fx.turnEndEvent(10, 1, "completed", { turnId: "t1" }),
    ]);

    const window = toDshEventWindow(vm);
    const steps = collect(window).filter((event): event is DshStepStartEvent => event.type === "step/start");
    const lastStep = steps.at(-1)!.data.step;
    const assistants = collect(window).filter(
      (event) => event.type === "assistant/message" && event.data.step === lastStep && event.data.turn === 1,
    );
    const reply = assistants.at(-1)!;
    if (reply.type !== "assistant/message") throw new Error("unreachable");
    expect(reply.data.message.content).toEqual([{ type: "text", text: "answer" }]);
    expect(reply.data.message.content.some((block) => (block.type as string) === "tool-call")).toBe(false);
    expectValidDshGrammar(window);
  });
});

describe("toDshEventWindow: tools", () => {
  const running = [
    fx.turnStartEvent(1, 1, { turnId: "t1" }),
    fx.stepStartEvent(2, 1, 1, { turnId: "t1", stepId: "s1" }),
    fx.toolCallEvent(3, "call-1", "bash", { turnId: "t1", stepId: "s1" }),
  ];

  it("emits tool/call without a result while the call is running", () => {
    const window = toDshEventWindow(foldSession(running));
    expect(typesOf(window)).toEqual(["turn/start", "step/start", "tool/call"]);
  });

  it("pairs tool/call with tool/result and copies isError/error verbatim", () => {
    const vm = foldSession([
      ...running,
      fx.toolResultEvent(4, "call-1", {
        turnId: "t1",
        stepId: "s1",
        isError: true,
        errorCode: "exit_1",
        text: "boom",
      }),
      fx.stepEndEvent(5, 1, 1, { turnId: "t1", stepId: "s1" }),
      fx.turnEndEvent(6, 1, "completed", { turnId: "t1" }),
    ]);
    const window = toDshEventWindow(vm);
    expect(typesOf(window)).toEqual(["turn/start", "step/start", "tool/call", "tool/result", "step/end", "turn/end"]);

    const result = collect(window)[3]!;
    if (result.type !== "tool/result") throw new Error("expected tool/result");
    expect(result.data.message.isError).toBe(true);
    expect(result.data.message.content).toEqual([{ type: "text", text: "boom" }]);
    expect(result.data.error).toEqual({ name: "tool_error", code: "exit_1", reason: "boom" });
  });
});

describe("toDshEventWindow: turn terminal reasons", () => {
  it("maps aborted and error turns to the DSH reason union", () => {
    const vm = foldSession([
      fx.turnStartEvent(1, 1, { turnId: "t1" }),
      fx.userMessageEvent(2, "stop", { turnId: "t1", rpcId: "rpc-a" }),
      fx.turnEndEvent(3, 1, "aborted", { turnId: "t1" }),
      fx.turnStartEvent(4, 2, { turnId: "t2" }),
      fx.userMessageEvent(5, "go", { turnId: "t2", rpcId: "rpc-b" }),
      fx.turnEndEvent(6, 2, "error", { turnId: "t2", errorMessage: "provider exploded" }),
    ]);
    const reasons = collect(toDshEventWindow(vm))
      .filter((event): event is DshTurnEndEvent => event.type === "turn/end")
      .map((event) => event.data.reason);

    expect(reasons).toEqual([
      { kind: "aborted", reason: { kind: "user" } },
      { kind: "error", error: { message: "provider exploded" } },
    ]);
  });

  it("maps interrupted and max_tokens turn ends", () => {
    const interrupted = foldSession([
      fx.turnStartEvent(1, 1, { turnId: "t1" }),
      fx.turnEndEvent(2, 1, "interrupted", { turnId: "t1" }),
    ]);
    const maxTokens = foldSession([
      fx.turnStartEvent(1, 1, { turnId: "t1" }),
      fx.turnEndEvent(2, 1, "max_tokens", { turnId: "t1" }),
    ]);
    const interruptedEnd = collect(toDshEventWindow(interrupted)).filter(
      (event): event is DshTurnEndEvent => event.type === "turn/end",
    );
    const maxTokensEnd = collect(toDshEventWindow(maxTokens)).filter(
      (event): event is DshTurnEndEvent => event.type === "turn/end",
    );
    expect(interruptedEnd.at(-1)?.data).toEqual({ turn: 1, reason: { kind: "interrupted" } });
    expect(maxTokensEnd.at(-1)?.data).toEqual({ turn: 1, reason: { kind: "max-tokens" } });
  });
});

describe("toDshEventWindow: non-conversation events", () => {
  it("ignores notices but still advances the window revision", () => {
    const base = goldenEvents();
    const baseVm = foldSession(base);
    const withNotices = foldSession([...base, fx.noticeCreatedEvent(9, "notice-1", 1, { turnId: "" })]);
    expect(withNotices.pendingApprovals).toHaveLength(1);

    const baseWindow = toDshEventWindow(baseVm);
    const noticeWindow = toDshEventWindow(withNotices);
    expect(noticeWindow.entries).toEqual(baseWindow.entries);
    expect(noticeWindow.revision).toBe(9);
    expect(JSON.stringify(noticeWindow)).not.toContain("notice");
  });

  it("skips unsupported/unknown events without placeholder conversation text", () => {
    const base = goldenEvents();
    const vm = foldSession([...base, fx.futureEvent(9, false), fx.unknownNativeEvent(10)]);
    expect(vm.unsupported.map((event) => event.type)).toEqual(["future/new_event"]);

    const window = toDshEventWindow(vm);
    expect(window.entries).toEqual(toDshEventWindow(foldSession(base)).entries);
    expect(JSON.stringify(window)).not.toContain("unsupported timeline item");
    expect(window.revision).toBe(10);
  });
});

describe("toDshEventWindow: window metadata", () => {
  it("passes hasMore through, defaulting to the ViewModel protocol flag", () => {
    const vm = foldSession(goldenEvents());
    expect(toDshEventWindow(vm).hasMore).toBe(false);
    expect(toDshEventWindow(vm, { hasMore: true }).hasMore).toBe(true);

    const olderVm = foldSession(goldenEvents(), { hasOlder: true });
    expect(toDshEventWindow(olderVm).hasMore).toBe(true);
    expect(toDshEventWindow(olderVm, { hasMore: false }).hasMore).toBe(false);
  });

  it("derives revision from the highest canonical seq and accepts an override", () => {
    const vm = foldSession(goldenEvents());
    expect(toDshEventWindow(vm).revision).toBe(vm.latestSeq);
    expect(toDshEventWindow(vm, { revision: 900 }).revision).toBe(900);
    expect(toDshEventWindow(emptySessionViewModel()).revision).toBe(0);
  });

  it("maps an empty ViewModel to an empty replace window", () => {
    const window = toDshEventWindow(emptySessionViewModel({ sessionId: "s", hasOlder: true }));
    expect(window.entries).toEqual([]);
    expect(window.change).toEqual({ kind: "replace", entries: [] });
    expect(window.hasMore).toBe(true);
    expect(window.revision).toBe(0);
  });
});

describe("toDshEventWindow: determinism and identity", () => {
  it("produces an identical window for the same ViewModel", () => {
    const vm = foldSession(goldenEvents());
    const first = toDshEventWindow(vm);
    const second = toDshEventWindow(vm);

    expect(first).toEqual(second);
    expect(JSON.stringify(first)).toBe(JSON.stringify(second));
    // A fresh fold from the same events must also map identically.
    expect(toDshEventWindow(foldSession(goldenEvents()))).toEqual(first);
  });

  it("carries the ViewModel rpcId as user/message.source.rpcId and never guesses one", () => {
    const vm = foldSession([
      fx.turnStartEvent(1, 1, { turnId: "t1" }),
      fx.userMessageEvent(2, "with id", { turnId: "t1", rpcId: "rpc-1" }),
      fx.userMessageEvent(3, "without id", { turnId: "t1" }),
      fx.turnEndEvent(4, 1, "completed", { turnId: "t1" }),
    ]);
    expect(vm.turns[0]!.userMessages.map((message) => message.rpcId)).toEqual(["rpc-1", ""]);

    const userEvents = collect(toDshEventWindow(vm)).filter(
      (event): event is DshUserMessageEvent => event.type === "user/message",
    );
    expect(userEvents).toHaveLength(2);
    expect(userEvents[0]!.data.source).toEqual({ kind: "user", rpcId: "rpc-1" });
    expect(userEvents[0]!.data.source.rpcId).toBe(vm.turns[0]!.userMessages[0]!.rpcId);
    expect("rpcId" in userEvents[1]!.data.source).toBe(false);
    expect(userEvents[1]!.data.id).not.toBe("");
  });
});

describe("toDshEventWindow: defensive ViewModel shapes", () => {
  it("renders an orphan tool result without inventing a tool/call", () => {
    const vm = foldSession([
      fx.turnStartEvent(1, 1, { turnId: "t1" }),
      fx.toolResultEvent(2, "orphan-call", { turnId: "t1", text: "output without a call" }),
      fx.turnEndEvent(3, 1, "completed", { turnId: "t1" }),
    ]);
    expect(vm.turns[0]!.toolCalls[0]!.orphan).toBe(true);

    const window = toDshEventWindow(vm);
    expect(typesOf(window)).toEqual(["turn/start", "step/start", "tool/result", "step/end", "turn/end"]);
    const result = collect(window)[2]!;
    if (result.type !== "tool/result") throw new Error("expected tool/result");
    expect(result.data.message.content).toEqual([{ type: "text", text: "output without a call" }]);
    expect(result.data.message.source.callId).toBe("orphan-call");
  });

  it("fills missing timestamps from the nearest neighbor so no event is epoch 0", () => {
    const vm = foldSession(goldenEvents());
    vm.turns[0]!.startedAt = 0;
    vm.turns[0]!.assistantMessages[0]!.tsUnixMs = 0;

    const window = toDshEventWindow(vm);
    for (const event of collect(window)) expect(event.time).toBeGreaterThan(0);
    expect(collect(window)[0]!.time).toBe(fx.TEST_TS_BASE + 2); // filled from user/message
    expect(collect(window)[3]!.time).toBe(fx.TEST_TS_BASE + 3); // filled from step/start
  });
});

describe("mappingCoverage", () => {
  it("stamps the mapping revision and vendor version", () => {
    expect(DSH_MAPPING_REVISION).toBe(1);
    expect(DSH_VENDOR_VERSION).toBe("0.3.0-rc.3");
    expect(DSH_BOUNDARY_SEQ_OFFSETS).toEqual({ turnStart: -0.25, stepStart: -0.15, stepEnd: 0.15, turnEnd: 0.25 });

    const coverage = mappingCoverage();
    expect(coverage.dshMappingRevision).toBe(DSH_MAPPING_REVISION);
    expect(coverage.dshVendorVersion).toBe(DSH_VENDOR_VERSION);
    expect(coverage.supported).toEqual([...DSH_SUPPORTED_CANONICAL_TYPES]);
    expect(mappingCoverage()).toEqual(coverage);
  });

  it("covers exactly the event types the golden window emits", () => {
    const coverage = mappingCoverage();
    const emitted = new Set(typesOf(toDshEventWindow(foldSession(goldenEvents()))));
    expect(new Set(coverage.supported)).toEqual(emitted);
    expect(coverage.foldedIntoViewModel).toContain("assistant/delta");
    expect(coverage.notRendered).toContain("notice_created");
    expect(coverage.notRendered).toContain("unknown_native");
  });
});

describe("attachment mapping", () => {
  it("maps AW image blocks to DSH attachment refs that the reader can resolve", () => {
    const user = create(ConversationEventSchema, {
      eventId: "evt-image-user",
      seq: 2n,
      tsUnixMs: 1_700_000_002_000n,
      type: "user/message",
      turnId: "t1",
      messageId: "m-img",
      clientMessageId: "rpc-1",
      body: create(EventBodySchema, {
        event: {
          case: "userMessage",
          value: create(UserMessageSchema, {
            rpcId: "rpc-1",
            content: [
              create(ContentBlockSchema, { block: { case: "text", value: create(TextBlockSchema, { text: "look" }) } }),
              create(ContentBlockSchema, {
                block: {
                  case: "image",
                  value: create(ImageBlockSchema, {
                    alt: "shot",
                    asset: create(AssetRefSchema, {
                      assetId: "asset-1",
                      mime: "image/png",
                      name: "shot.png",
                      size: 3n,
                      sha256: "abc",
                      url: "/api/v1/assets/asset-1/content?sig=x",
                    }),
                  }),
                },
              }),
            ],
          }),
        },
      }),
    });
    const vm = foldSession([
      fx.turnStartEvent(1, 1, { turnId: "t1" }),
      user,
      fx.turnEndEvent(3, 1, "completed", { turnId: "t1" }),
    ]);
    const window = toDshEventWindow(vm);
    const userEvent = collect(window).find((event) => event.type === "user/message") as DshUserMessageEvent | undefined;
    expect(userEvent).toBeDefined();
    const blocks = userEvent!.data.content as unknown as Array<Record<string, unknown>>;
    const image = blocks.find((block) => block.type === "image");
    expect(image).toEqual({
      type: "image",
      attachment: {
        attachmentId: "asset-1",
        mediaType: "image/png",
        name: "shot.png",
        size: 3,
        sha256: "abc",
        width: 240,
        height: 240,
      },
    });
  });
});


describe("toDshEventWindow: 0.3 durable-only output", () => {
  it("emits only durable event entries and replace changes even while streaming", () => {
    const vm = foldSession([
      fx.turnStartEvent(1, 1, { turnId: "t1" }),
      fx.userMessageEvent(2, "stream", { turnId: "t1", clientMessageId: "cm-stream" }),
      fx.stepStartEvent(3, 1, 1, { turnId: "t1", stepId: "s1" }),
      fx.assistantDeltaEvent(4, "hel", { turnId: "t1", stepId: "s1", messageId: "m1" }),
      fx.assistantDeltaEvent(5, "lo", { turnId: "t1", stepId: "s1", messageId: "m1" }),
    ]);
    const window = toDshEventWindow(vm);
    expect(window.change.kind).toBe("replace");
    expect(window.entries.length).toBeGreaterThan(0);
    // 0.3's wider event union also has transient `assistant/live-chunk` rows and
    // `settle-assistant` changes; AW folds deltas into durable assistant/message
    // events, so it never emits those and cannot lose a settlement.
    for (const entry of window.entries) {
      expect(entry.type).toBe("event");
    }
    expect(window.entries.some((entry) => entry.event.type.startsWith("assistant/live-chunk"))).toBe(false);
  });
});
