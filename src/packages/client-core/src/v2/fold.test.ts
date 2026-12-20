import { describe, expect, it } from "vitest";
import { EventLogStore } from "./eventLog";
import { UnsupportedEvent } from "./errors";
import { foldSession } from "./fold";
import * as fx from "./testFixtures";

describe("foldSession", () => {
  it("folds turns, steps, user and assistant messages in seq order", () => {
    const events = [
      fx.turnStartEvent(1, 0, { turnId: "turn-a" }),
      fx.userMessageEvent(2, "do the thing", { turnId: "turn-a", rpcId: "rpc-1" }),
      fx.stepStartEvent(3, 0, 0, { turnId: "turn-a", stepId: "step-a" }),
      fx.assistantMessageEvent(4, "done", { turnId: "turn-a", stepId: "step-a", messageId: "msg-a" }),
      fx.stepEndEvent(5, 0, 0, { turnId: "turn-a", stepId: "step-a" }),
      fx.turnEndEvent(6, 0, "completed", { turnId: "turn-a" }),
    ];
    const vm = foldSession(events);

    expect(vm.turns).toHaveLength(1);
    const turn = vm.turns[0]!;
    expect(turn.turnId).toBe("turn-a");
    expect(turn.index).toBe(0);
    expect(turn.status).toBe("completed");
    expect(turn.steps).toHaveLength(1);
    expect(turn.steps[0]!.messageIds).toEqual(["msg-a"]);
    expect(turn.userMessages).toHaveLength(1);
    expect(turn.userMessages[0]!.text).toBe("do the thing");
    expect(turn.userMessages[0]!.rpcId).toBe("rpc-1");
    expect(turn.assistantMessages).toHaveLength(1);
    expect(turn.assistantMessages[0]!.text).toBe("done");
    expect(turn.assistantMessages[0]!.status).toBe("settled");
    expect(vm.latestTs).toBe(fx.TEST_TS_BASE + 6);
    expect(vm.latestSeq).toBe(6);
    expect(vm.runtime.state).toBe("idle");
  });

  it("ignores stray step/end and turn/end boundaries that have no matching start", () => {
    // A connector identity-scheme replay can leave a new step/end and turn/end
    // whose start boundaries were rejected as duplicates. They must not be
    // synthesized into an empty completed turn (which rendered a second
    // "已完成，用时 1 秒" row below the real answer).
    const vm = foldSession([
      fx.turnStartEvent(1, 0, { turnId: "turn-a" }),
      fx.userMessageEvent(2, "question", { turnId: "turn-a", rpcId: "rpc-1" }),
      fx.stepStartEvent(3, 0, 0, { turnId: "turn-a", stepId: "step-a" }),
      fx.assistantMessageEvent(4, "answer", { turnId: "turn-a", stepId: "step-a", messageId: "msg-a" }),
      fx.stepEndEvent(5, 0, 0, { turnId: "turn-a", stepId: "step-a" }),
      fx.turnEndEvent(6, 0, "completed", { turnId: "turn-a" }),
      fx.stepEndEvent(7, 1, 1, { turnId: "turn-b", stepId: "step-b" }),
      fx.turnEndEvent(8, 1, "completed", { turnId: "turn-b" }),
    ]);

    expect(vm.turns).toHaveLength(1);
    expect(vm.turns[0]!.turnId).toBe("turn-a");
    expect(vm.turns[0]!.status).toBe("completed");
    expect(vm.turns[0]!.steps).toHaveLength(1);
  });

  it("does not create a step from a step/end with an unknown step id", () => {
    const vm = foldSession([
      fx.turnStartEvent(1, 0, { turnId: "turn-a" }),
      fx.stepStartEvent(2, 0, 0, { turnId: "turn-a", stepId: "step-a" }),
      fx.stepEndEvent(3, 0, 0, { turnId: "turn-a", stepId: "step-missing" }),
      fx.turnEndEvent(4, 0, "completed", { turnId: "turn-a" }),
    ]);
    expect(vm.turns).toHaveLength(1);
    expect(vm.turns[0]!.steps).toHaveLength(1);
    expect(vm.turns[0]!.steps[0]!.stepId).toBe("step-a");
  });

  it("ignores a legacy orphan turn/end without turnId instead of closing the previous turn", () => {
    // Legacy events may have no turn_id at all. An orphan turn/end whose
    // ordinal matches no retained turn must not fall back to the most recent
    // turn and overwrite its status/end time.
    const vm = foldSession([
      fx.turnStartEvent(1, 0),
      fx.userMessageEvent(2, "legacy question", { rpcId: "rpc-legacy" }),
      fx.turnEndEvent(3, 0, "completed"),
      fx.stepEndEvent(4, 1, 1),
      fx.turnEndEvent(5, 1, "aborted"),
    ]);
    expect(vm.turns).toHaveLength(1);
    const turn = vm.turns[0]!;
    expect(turn.status).toBe("completed");
    expect(turn.reason).toBe("completed");
    expect(turn.endSeq).toBe(3);
    expect(turn.endedAt).toBe(fx.TEST_TS_BASE + 3);
    expect(turn.steps).toHaveLength(0);
    expect(vm.runtime.state).toBe("idle");
  });

  it("still closes a legacy turn when the ordinal hint matches", () => {
    const vm = foldSession([
      fx.turnStartEvent(1, 0),
      fx.userMessageEvent(2, "legacy question", { rpcId: "rpc-legacy-2" }),
      fx.stepStartEvent(3, 0, 0),
      fx.stepEndEvent(4, 0, 0),
      fx.turnEndEvent(5, 0, "completed"),
    ]);
    expect(vm.turns).toHaveLength(1);
    expect(vm.turns[0]!.status).toBe("completed");
    expect(vm.turns[0]!.endSeq).toBe(5);
    expect(vm.turns[0]!.steps).toHaveLength(1);
    expect(vm.turns[0]!.steps[0]!.status).toBe("ended");
  });

  it("streams assistant deltas and lets assistant/message settle the same message_id", () => {
    const base = [
      fx.turnStartEvent(1, 0, { turnId: "t" }),
      fx.assistantDeltaEvent(2, "hel", { turnId: "t", messageId: "m1" }),
      fx.assistantDeltaEvent(3, "lo", { turnId: "t", messageId: "m1" }),
    ];
    const streaming = foldSession(base);
    expect(streaming.turns[0]!.assistantMessages[0]!.status).toBe("streaming");
    expect(streaming.turns[0]!.assistantMessages[0]!.text).toBe("hello");

    const settled = foldSession([
      ...base,
      fx.assistantMessageEvent(4, "hello world", { turnId: "t", messageId: "m1", usage: true }),
      fx.turnEndEvent(5, 0, "completed", { turnId: "t" }),
    ]);
    const message = settled.turns[0]!.assistantMessages[0]!;
    expect(message.status).toBe("settled");
    expect(message.text).toBe("hello world");
    expect(message.usage?.outputTokens).toBe(20);
    expect(settled.turns[0]!.assistantMessages).toHaveLength(1);

    // Deltas arriving after the settlement must not rewrite it.
    const late = foldSession([
      ...base,
      fx.assistantMessageEvent(4, "hello world", { turnId: "t", messageId: "m1" }),
      fx.assistantDeltaEvent(5, "!!", { turnId: "t", messageId: "m1" }),
    ]);
    expect(late.turns[0]!.assistantMessages[0]!.text).toBe("hello world");
  });

  it("adopts the settlement step and seq for a message first seen through deltas", () => {
    // Codex relays deltas without turn/step coordinates and settles the text
    // later, after the step's reasoning item. Keeping the first-chunk seq placed
    // the answer inside the previous tool step, so the completed-turn fold hid
    // the reply behind "已完成，用时 …".
    const vm = foldSession([
      fx.turnStartEvent(1, 0, { turnId: "t" }),
      fx.stepStartEvent(2, 0, 0, { turnId: "t", stepId: "step-tools" }),
      fx.assistantDeltaEvent(3, "answer", { messageId: "m1" }),
      fx.stepEndEvent(4, 0, 0, { turnId: "t", stepId: "step-tools" }),
      fx.stepStartEvent(5, 0, 1, { turnId: "t", stepId: "step-answer" }),
      fx.assistantMessageEvent(6, "thinking", { turnId: "t", stepId: "step-answer", messageId: "m2" }),
      fx.assistantMessageEvent(7, "answer", { turnId: "t", stepId: "step-answer", messageId: "m1" }),
      fx.stepEndEvent(8, 0, 1, { turnId: "t", stepId: "step-answer" }),
      fx.turnEndEvent(9, 0, "completed", { turnId: "t" }),
    ]);
    const message = vm.turns[0]!.assistantMessages.find((candidate) => candidate.messageId === "m1")!;
    expect(message.stepId).toBe("step-answer");
    expect(message.seq).toBe(7);
    expect(message.status).toBe("settled");
    expect(vm.turns[0]!.steps[1]!.messageIds).toEqual(["m2", "m1"]);
  });

  it("marks interrupted settlements and keeps turn/end reason verbatim", () => {
    const vm = foldSession([
      fx.turnStartEvent(1, 0, { turnId: "t" }),
      fx.assistantMessageEvent(2, "partial", { turnId: "t", messageId: "m1", interrupted: true }),
      fx.turnEndEvent(3, 0, "interrupted", { turnId: "t" }),
    ]);
    expect(vm.turns[0]!.status).toBe("interrupted");
    expect(vm.turns[0]!.reason).toBe("interrupted");
    expect(vm.turns[0]!.assistantMessages[0]!.status).toBe("interrupted");
    expect(vm.runtime.state).toBe("interrupted");
  });

  it("keeps streamed deltas when an interrupted settlement has no content", () => {
    const vm = foldSession([
      fx.turnStartEvent(1, 0, { turnId: "t" }),
      fx.assistantDeltaEvent(2, "partial ", { turnId: "t", messageId: "m1" }),
      fx.assistantDeltaEvent(3, "answer", { turnId: "t", messageId: "m1" }),
      fx.assistantMessageEvent(4, "", { turnId: "t", messageId: "m1", interrupted: true }),
      fx.turnEndEvent(5, 0, "interrupted", { turnId: "t" }),
    ]);
    const message = vm.turns[0]!.assistantMessages[0]!;
    expect(message.status).toBe("interrupted");
    expect(message.text).toBe("partial answer");
  });

  it.each([
    ["completed", "completed"],
    ["aborted", "aborted"],
    ["interrupted", "interrupted"],
    ["error", "error"],
    ["max_tokens", "max_tokens"],
    ["something-new", "unknown"],
  ])("maps turn/end reason %s to status %s", (reason, expected) => {
    const vm = foldSession([
      fx.turnStartEvent(1, 0, { turnId: "t" }),
      fx.turnEndEvent(2, 0, reason, { turnId: "t" }),
    ]);
    expect(vm.turns[0]!.status).toBe(expected);
    expect(vm.turns[0]!.reason).toBe(reason);
  });

  it("pairs tool/call and tool/result by call_id and copies is_error", () => {
    const vm = foldSession([
      fx.turnStartEvent(1, 0, { turnId: "t" }),
      fx.toolCallEvent(2, "call-1", "bash", { turnId: "t", stepId: "s1" }),
      fx.toolResultEvent(3, "call-1", { turnId: "t", isError: true, errorCode: "exit_1", text: "boom" }),
      fx.turnEndEvent(4, 0, "completed", { turnId: "t" }),
    ]);
    const tool = vm.turns[0]!.toolCalls[0]!;
    expect(tool.callId).toBe("call-1");
    expect(tool.name).toBe("bash");
    expect(tool.status).toBe("failed");
    expect(tool.isError).toBe(true);
    expect(tool.result?.isError).toBe(true);
    expect(tool.result?.error?.code).toBe("exit_1");
    expect(tool.result?.content[0]).toEqual({ type: "text", text: "boom" });
  });

  it("keeps an orphan tool result visible instead of dropping it", () => {
    const vm = foldSession([
      fx.turnStartEvent(1, 0, { turnId: "t" }),
      fx.toolResultEvent(2, "call-orphan", { turnId: "t", text: "late" }),
      fx.turnEndEvent(3, 0, "completed", { turnId: "t" }),
    ]);
    const tool = vm.turns[0]!.toolCalls[0]!;
    expect(tool.callId).toBe("call-orphan");
    expect(tool.orphan).toBe(true);
    expect(tool.result?.content[0]).toEqual({ type: "text", text: "late" });
  });

  it("merges notice_created / notice_resolved by notice_id + revision", () => {
    const pending = foldSession([
      fx.turnStartEvent(1, 0, { turnId: "t" }),
      fx.noticeCreatedEvent(2, "notice-1", 1, { turnId: "t" }),
    ]);
    expect(pending.pendingApprovals).toHaveLength(1);
    expect(pending.pendingApprovals[0]!.status).toBe("pending");

    const superseded = foldSession([
      fx.turnStartEvent(1, 0, { turnId: "t" }),
      fx.noticeCreatedEvent(2, "notice-1", 1, { turnId: "t" }),
      fx.noticeCreatedEvent(3, "notice-1", 2, { turnId: "t", title: "Approve v2?" }),
      // A stale resolution for the old revision must not resolve revision 2.
      fx.noticeResolvedEvent(4, "notice-1", 1, "allowed_once", { turnId: "t" }),
    ]);
    expect(superseded.notices).toHaveLength(1);
    expect(superseded.notices[0]!.revision).toBe(2);
    expect(superseded.notices[0]!.status).toBe("pending");
    expect(superseded.notices[0]!.title).toBe("Approve v2?");
    expect(superseded.pendingApprovals).toHaveLength(1);

    const resolved = foldSession([
      fx.turnStartEvent(1, 0, { turnId: "t" }),
      fx.noticeCreatedEvent(2, "notice-1", 2, { turnId: "t" }),
      fx.noticeResolvedEvent(3, "notice-1", 2, "allowed_always", { turnId: "t", optionId: "always" }),
    ]);
    expect(resolved.notices[0]!.status).toBe("resolved");
    expect(resolved.notices[0]!.resolution).toBe("allowed_always");
    expect(resolved.notices[0]!.resolvedOptionId).toBe("always");
    expect(resolved.pendingApprovals).toHaveLength(0);
  });

  it("reports unknown non-ignorable events and skips ignorable ones", () => {
    const vm = foldSession([
      fx.turnStartEvent(1, 0, { turnId: "t" }),
      fx.futureEvent(2, false),
      fx.futureEvent(3, true),
      fx.unknownNativeEvent(4),
      fx.turnEndEvent(5, 0, "completed", { turnId: "t" }),
    ]);
    expect(vm.unsupported).toHaveLength(1);
    expect(vm.unsupported[0]!.type).toBe("future/new_event");
    expect(vm.unsupported[0]!.seq).toBe(2);

    expect(() =>
      foldSession([fx.futureEvent(1, false)], { strictUnsupported: true }),
    ).toThrow(UnsupportedEvent);
  });

  it("uses runtime_state events as authoritative and derives idle otherwise", () => {
    const fromEvents = foldSession([
      fx.turnStartEvent(1, 0, { turnId: "t" }),
      fx.runtimeStateEvent(2, "waiting_approval", { turnId: "t", reason: "approval pending" }),
      fx.turnEndEvent(3, 0, "completed", { turnId: "t" }),
    ]);
    expect(fromEvents.runtime.state).toBe("waiting_approval");
    expect(fromEvents.runtime.reason).toBe("approval pending");
    expect(fromEvents.runtime.source).toBe("event");

    const derived = foldSession([
      fx.turnStartEvent(1, 0, { turnId: "t" }),
      fx.turnEndEvent(2, 0, "completed", { turnId: "t" }),
    ]);
    expect(derived.runtime.state).toBe("idle");
    expect(derived.runtime.source).toBe("derived");
  });

  it("drops an optimistic echo once the durable user message is present", () => {
    const vm = foldSession([
      fx.turnStartEvent(1, 0, { turnId: "t" }),
      fx.userMessageEvent(2, "durable", { turnId: "t", rpcId: "rpc-1" }),
      fx.userMessageEvent(3, "optimistic echo", {
        turnId: "t",
        rpcId: "rpc-1",
        eventId: "optimistic:local-1",
      }),
    ]);
    expect(vm.turns[0]!.userMessages).toHaveLength(1);
    expect(vm.turns[0]!.userMessages[0]!.text).toBe("durable");
  });

  it("keeps two durable user messages that collide on rpc_id in different turns (production regression)", () => {
    // Session 00182c09: a connector bug reused one rpc id for two real sends.
    // The fold must render both questions, not silently drop the second one.
    const vm = foldSession([
      fx.turnStartEvent(1, 0, { turnId: "turn-a" }),
      fx.userMessageEvent(2, "which model?", { turnId: "turn-a", rpcId: "shared-rpc" }),
      fx.stepStartEvent(3, 0, 0, { turnId: "turn-a", stepId: "step-a" }),
      fx.assistantMessageEvent(4, "model A", { turnId: "turn-a", stepId: "step-a", messageId: "msg-a" }),
      fx.stepEndEvent(5, 0, 0, { turnId: "turn-a", stepId: "step-a" }),
      fx.turnEndEvent(6, 0, "completed", { turnId: "turn-a" }),
      fx.turnStartEvent(7, 1, { turnId: "turn-b" }),
      fx.userMessageEvent(8, "make the dialog opaque", { turnId: "turn-b", rpcId: "shared-rpc" }),
      fx.stepStartEvent(9, 1, 0, { turnId: "turn-b", stepId: "step-b" }),
      fx.assistantMessageEvent(10, "done", { turnId: "turn-b", stepId: "step-b", messageId: "msg-b" }),
      fx.stepEndEvent(11, 1, 0, { turnId: "turn-b", stepId: "step-b" }),
      fx.turnEndEvent(12, 1, "completed", { turnId: "turn-b" }),
    ]);

    expect(vm.turns).toHaveLength(2);
    expect(vm.turns[0]!.userMessages.map((message) => message.text)).toEqual(["which model?"]);
    expect(vm.turns[1]!.userMessages.map((message) => message.text)).toEqual(["make the dialog opaque"]);
    expect(vm.turns[1]!.userMessages[0]!.rpcId).toBe("shared-rpc");
    // DSH keys input-message contexts by data.id, so the collided messages must
    // not share a message id or the renderer would merge them into one bubble.
    expect(vm.turns[0]!.userMessages[0]!.messageId).not.toBe(vm.turns[1]!.userMessages[0]!.messageId);
  });

  it("replaces an optimistic echo with the durable message even when the echo has the lower seq", () => {
    const vm = foldSession([
      fx.turnStartEvent(1, 0, { turnId: "t" }),
      fx.userMessageEvent(2, "hello", {
        turnId: "t",
        rpcId: "rpc-1",
        eventId: "optimistic:local-1",
      }),
      fx.userMessageEvent(3, "hello", { turnId: "t", rpcId: "rpc-1" }),
    ]);

    expect(vm.turns[0]!.userMessages).toHaveLength(1);
    // The durable event (seq 3) survived; the lower-seq echo (seq 2) is gone.
    expect(vm.turns[0]!.userMessages[0]!.seq).toBe(3);
  });

  it("drops an optimistic echo queued after the durable message", () => {
    const vm = foldSession([
      fx.turnStartEvent(1, 0, { turnId: "t" }),
      fx.userMessageEvent(2, "hello", { turnId: "t", rpcId: "rpc-1" }),
      fx.userMessageEvent(3, "hello", {
        turnId: "t",
        rpcId: "rpc-1",
        eventId: "optimistic:local-1",
      }),
    ]);

    expect(vm.turns[0]!.userMessages).toHaveLength(1);
    expect(vm.turns[0]!.userMessages[0]!.seq).toBe(2);
  });

  it("keeps the first of two optimistic echoes carrying the same rpc_id", () => {
    const vm = foldSession([
      fx.turnStartEvent(1, 0, { turnId: "t" }),
      fx.userMessageEvent(2, "queued twice", {
        turnId: "t",
        rpcId: "rpc-1",
        eventId: "optimistic:local-1",
      }),
      fx.userMessageEvent(3, "queued twice", {
        turnId: "t",
        rpcId: "rpc-1",
        eventId: "optimistic:local-2",
      }),
    ]);

    expect(vm.turns[0]!.userMessages).toHaveLength(1);
    expect(vm.turns[0]!.userMessages[0]!.seq).toBe(2);
  });

  it("adopts a live streamed message into its durable settlement", () => {
    const events = [
      fx.turnStartEvent(1, 0, { turnId: "turn-a" }),
      fx.stepStartEvent(2, 0, 0, { turnId: "turn-a", stepId: "step-a" }),
      fx.assistantDeltaEvent(3, "hel", {
        turnId: "turn-a",
        stepId: "step-a",
        messageId: "stream:turn-a:step-a",
      }),
      fx.assistantMessageEvent(4, "hello world", {
        turnId: "turn-a",
        stepId: "step-a",
        messageId: "msg-a",
      }),
      fx.stepEndEvent(5, 0, 0, { turnId: "turn-a", stepId: "step-a" }),
      fx.turnEndEvent(6, 0, "completed", { turnId: "turn-a" }),
    ];
    const vm = foldSession(events);
    expect(vm.turns[0]!.assistantMessages).toHaveLength(1);
    const message = vm.turns[0]!.assistantMessages[0]!;
    expect(message.messageId).toBe("msg-a");
    expect(message.text).toBe("hello world");
    expect(message.status).toBe("settled");
    // A delta that arrives after the settlement must append to the same
    // message (the provisional id stays aliased), never create a second bubble.
    const late = foldSession([
      ...events,
      fx.assistantDeltaEvent(7, "!", {
        turnId: "turn-a",
        stepId: "step-a",
        messageId: "stream:turn-a:step-a",
      }),
    ]);
    expect(late.turns[0]!.assistantMessages).toHaveLength(1);
    expect(late.turns[0]!.assistantMessages[0]!.text).toBe("hello world");
  });

  it("does not re-adopt a streamed message for a later split settlement part", () => {
    const vm = foldSession([
      fx.turnStartEvent(1, 0, { turnId: "t" }),
      fx.stepStartEvent(2, 0, 0, { turnId: "t", stepId: "s" }),
      fx.assistantDeltaEvent(3, "part0 streamed", {
        turnId: "t",
        stepId: "s",
        messageId: "stream:t:s",
      }),
      // Oversized settlement split into part0 (streamed message id adopted)
      // and part1 (own `:part1` id).
      fx.assistantMessageEvent(4, "part0", { turnId: "t", stepId: "s", messageId: "m0" }),
      fx.assistantMessageEvent(5, "part1", { turnId: "t", stepId: "s", messageId: "m0:part1" }),
      fx.stepEndEvent(6, 0, 0, { turnId: "t", stepId: "s" }),
      fx.turnEndEvent(7, 0, "completed", { turnId: "t" }),
    ]);
    const turn = vm.turns[0]!;
    const messages = turn.assistantMessages;
    expect(messages.map((message) => message.messageId)).toEqual(["m0", "m0:part1"]);
    expect(messages.map((message) => message.text)).toEqual(["part0", "part1"]);
    expect(messages.map((message) => message.status)).toEqual(["settled", "settled"]);
    expect(messages.map((message) => message.text).join("")).toBe("part0part1");
    expect(turn.steps[0]!.messageIds).toEqual(["m0", "m0:part1"]);
  });

  it("consumes the provisional alias even when part0 keeps the streamed id", () => {
    const vm = foldSession([
      fx.turnStartEvent(1, 0, { turnId: "t" }),
      fx.stepStartEvent(2, 0, 0, { turnId: "t", stepId: "s" }),
      fx.assistantDeltaEvent(3, "streamed", {
        turnId: "t",
        stepId: "s",
        messageId: "stream:t:s",
      }),
      fx.assistantMessageEvent(4, "part0", { turnId: "t", stepId: "s", messageId: "stream:t:s" }),
      fx.assistantMessageEvent(5, "part1", {
        turnId: "t",
        stepId: "s",
        messageId: "stream:t:s:part1",
      }),
      fx.stepEndEvent(6, 0, 0, { turnId: "t", stepId: "s" }),
      fx.turnEndEvent(7, 0, "completed", { turnId: "t" }),
    ]);
    const turn = vm.turns[0]!;
    const messages = turn.assistantMessages;
    expect(messages.map((message) => message.messageId)).toEqual(["stream:t:s", "stream:t:s:part1"]);
    expect(messages.map((message) => message.text)).toEqual(["part0", "part1"]);
    expect(messages.map((message) => message.status)).toEqual(["settled", "settled"]);
    expect(turn.steps[0]!.messageIds).toEqual(["stream:t:s", "stream:t:s:part1"]);
  });

  it("reparents an ACP delta anchored before turn/start into its settled turn", () => {
    // ACP streaming deltas carry no turn/step coordinates. When the delta
    // arrives before turn/start it is anchored to an implicit placeholder
    // turn; the durable settlement names the real turn and step and must move
    // the message there instead of leaving a phantom turn or splitting part1.
    const vm = foldSession([
      fx.assistantDeltaEvent(1, "hel", { messageId: "m-acp" }),
      fx.assistantDeltaEvent(2, "lo", { messageId: "m-acp" }),
      fx.turnStartEvent(3, 0, { turnId: "t-acp" }),
      fx.stepStartEvent(4, 0, 0, { turnId: "t-acp", stepId: "s-acp" }),
      fx.assistantMessageEvent(5, "hello", { turnId: "t-acp", stepId: "s-acp", messageId: "m-acp" }),
      fx.stepEndEvent(6, 0, 0, { turnId: "t-acp", stepId: "s-acp" }),
      fx.turnEndEvent(7, 0, "completed", { turnId: "t-acp" }),
    ]);
    expect(vm.turns).toHaveLength(1);
    const turn = vm.turns[0]!;
    expect(turn.turnId).toBe("t-acp");
    expect(turn.status).toBe("completed");
    expect(turn.assistantMessages).toHaveLength(1);
    const message = turn.assistantMessages[0]!;
    expect(message.messageId).toBe("m-acp");
    expect(message.text).toBe("hello");
    expect(message.status).toBe("settled");
    expect(message.stepId).toBe("s-acp");
    expect(turn.steps).toHaveLength(1);
    expect(turn.steps[0]!.messageIds).toEqual(["m-acp"]);
  });

  it("moves a delta anchored to the previous turn into the newly started turn", () => {
    const vm = foldSession([
      fx.turnStartEvent(1, 0, { turnId: "t-old" }),
      fx.userMessageEvent(2, "old", { turnId: "t-old", rpcId: "rpc-old" }),
      fx.assistantMessageEvent(3, "old answer", { turnId: "t-old", stepId: "s-old", messageId: "m-old" }),
      fx.turnEndEvent(4, 0, "completed", { turnId: "t-old" }),
      // The next answer's delta arrives before its turn/start; with no
      // coordinates it anchors to t-old.
      fx.assistantDeltaEvent(5, "new ans", { messageId: "m-new" }),
      fx.turnStartEvent(6, 1, { turnId: "t-new" }),
      fx.stepStartEvent(7, 1, 0, { turnId: "t-new", stepId: "s-new" }),
      fx.assistantMessageEvent(8, "new answer", { turnId: "t-new", stepId: "s-new", messageId: "m-new" }),
      fx.stepEndEvent(9, 1, 0, { turnId: "t-new", stepId: "s-new" }),
      fx.turnEndEvent(10, 1, "completed", { turnId: "t-new" }),
    ]);
    expect(vm.turns).toHaveLength(2);
    const oldTurn = vm.turns.find((turn) => turn.turnId === "t-old")!;
    const newTurn = vm.turns.find((turn) => turn.turnId === "t-new")!;
    expect(oldTurn.assistantMessages.map((message) => message.messageId)).toEqual(["m-old"]);
    expect(newTurn.assistantMessages.map((message) => message.messageId)).toEqual(["m-new"]);
    expect(newTurn.assistantMessages[0]!.text).toBe("new answer");
    expect(newTurn.assistantMessages[0]!.status).toBe("settled");
    expect(newTurn.assistantMessages[0]!.stepId).toBe("s-new");
    expect(newTurn.steps).toHaveLength(1);
    expect(newTurn.steps[0]!.messageIds).toEqual(["m-new"]);
    expect(oldTurn.steps).toHaveLength(1);
    expect(oldTurn.steps[0]!.messageIds).toEqual(["m-old"]);
  });

  it("cleans implicit step/attempt scaffolding when the placeholder's only message moves", () => {
    const vm = foldSession([
      // Delta + attempt before any turn/start: both land on `__implicit`.
      fx.assistantDeltaEvent(1, "streamed", {
        messageId: "m-scaffold",
        stepId: "s-old",
      }),
      fx.assistantAttemptEvent(2, "failed", {
        attemptId: "a-old",
        stepId: "s-old",
        errorMessage: "retry",
      }),
      fx.turnStartEvent(3, 0, { turnId: "t-real" }),
      fx.stepStartEvent(4, 0, 0, { turnId: "t-real", stepId: "s-new" }),
      fx.assistantMessageEvent(5, "final", {
        turnId: "t-real",
        stepId: "s-new",
        messageId: "m-scaffold",
      }),
      fx.stepEndEvent(6, 0, 0, { turnId: "t-real", stepId: "s-new" }),
      fx.turnEndEvent(7, 0, "completed", { turnId: "t-real" }),
    ]);
    expect(vm.turns).toHaveLength(1);
    const turn = vm.turns[0]!;
    expect(turn.turnId).toBe("t-real");
    expect(turn.steps).toHaveLength(1);
    expect(turn.steps[0]!.stepId).toBe("s-new");
    expect(turn.steps[0]!.messageIds).toEqual(["m-scaffold"]);
    expect(turn.assistantMessages).toHaveLength(1);
    expect(turn.assistantMessages[0]!.text).toBe("final");
    expect(turn.assistantMessages[0]!.stepId).toBe("s-new");
    expect(vm.attempts).toHaveLength(1);
    expect(vm.attempts[0]).toMatchObject({ attemptId: "a-old", turnId: "t-real" });
  });

  it("keeps running when a stale idle runtime frame races an open turn", () => {
    const events = [
      fx.turnStartEvent(1, 0, { turnId: "turn-a" }),
      fx.stepStartEvent(2, 0, 0, { turnId: "turn-a", stepId: "step-a" }),
      fx.toolCallEvent(3, "bash", "{}", { turnId: "turn-a", stepId: "step-a", callId: "call-1" }),
    ];
    // A transient runtime frame lost across a reconnect still claims idle, but
    // the durable window shows the Turn is open; the running clock must stay.
    const vm = foldSession(events, {
      runtime: {
        state: "idle",
        rawState: "idle",
        reason: "",
        turnId: "turn-a",
        updatedAtUnixMs: fx.TEST_TS_BASE + 60_000,
        source: "frame",
      },
    });
    expect(vm.runtime.state).toBe("running");
    expect(vm.turns[0]!.status).toBe("running");
  });

  it("is deterministic across replay chunking and duplicate replays (property)", () => {
    for (let seed = 1; seed <= 25; seed += 1) {
      const rng = fx.mulberry32(seed);
      const log = fx.randomEventLog(rng);

      const batch = new EventLogStore();
      batch.appendEvents(log);
      const batchView = foldSession(batch.getWindow());

      const chunked = new EventLogStore();
      let cursor = 0;
      while (cursor < log.length) {
        const size = fx.randomInt(rng, 1, 3);
        chunked.appendEvents(log.slice(cursor, cursor + size));
        cursor += size;
      }
      expect(chunked.getWindow()).toEqual(batch.getWindow());
      expect(foldSession(chunked.getWindow())).toEqual(batchView);

      // Replaying everything a second time is a no-op.
      chunked.appendEvents(log);
      expect(foldSession(chunked.getWindow())).toEqual(batchView);
      expect(foldSession([...log, ...log])).toEqual(batchView);
    }
  });

  it("folds snapshot windows and full replays of the same events identically (property)", () => {
    for (let seed = 101; seed <= 125; seed += 1) {
      const log = fx.randomEventLog(fx.mulberry32(seed));
      const snapshotStore = new EventLogStore();
      snapshotStore.applySnapshot(1n, BigInt(log.length), log, false);

      const replayStore = new EventLogStore();
      replayStore.appendEvents(log);

      const fromSnapshot = foldSession(snapshotStore.getWindow(), { hasOlder: false });
      const fromReplay = foldSession(replayStore.getWindow(), { hasOlder: false });
      expect(fromSnapshot).toEqual(fromReplay);
    }
  });
});

describe("foldSession queue seed from snapshot frame", () => {
  const queueSeed = {
    revision: 3,
    cause: "enqueue",
    items: [
      {
        itemId: "seed-item",
        placement: "next-turn",
        position: 0,
        revision: 3,
        clientItemId: "seed-item",
        contentJson: "{}",
        createdAtUnixMs: 1,
        state: "queued",
        lastErrorJson: "",
      },
    ],
  };

  it("uses the snapshot-frame queue when the window has no queue_state event", () => {
    const vm = foldSession([], { queue: queueSeed });
    expect(vm.queue?.revision).toBe(3);
    expect(vm.queue?.items.map((item) => item.itemId)).toEqual(["seed-item"]);
  });

  it("prefers an event-derived queue_state with a newer revision", () => {
    const vm = foldSession([fx.queueStateEvent(1, 4, { itemIds: ["live-item"] })], { queue: queueSeed });
    expect(vm.queue?.revision).toBe(4);
    expect(vm.queue?.items.map((item) => item.itemId)).toEqual(["live-item"]);
  });

  it("keeps the event-derived queue when the seed revision is older", () => {
    const vm = foldSession([fx.queueStateEvent(1, 2, { itemIds: ["old-event"] })], { queue: queueSeed });
    expect(vm.queue?.revision).toBe(3);
    expect(vm.queue?.items.map((item) => item.itemId)).toEqual(["seed-item"]);
  });
});
