import { create } from "@bufbuild/protobuf";
import { RuntimeStatusFrameSchema } from "@waystation/protocol-bindings/v2/common";
import { describe, expect, it, afterEach, vi } from "vitest";
import {
  NoOpenSessionError,
  ProtocolMismatch,
  RemoteProtocolError,
  SyncTimeoutError,
} from "./errors";
import { foldSession } from "./fold";
import { SessionSyncController, type SessionSyncOptions } from "./sync";
import type { SessionViewModel } from "./types";
import * as fx from "./testFixtures";

const SID = fx.TEST_SESSION_ID;

interface Rig {
  transport: fx.FakeTransport;
  controller: SessionSyncController;
}

const rigs: SessionSyncController[] = [];

function createRig(overrides: Partial<SessionSyncOptions> = {}): Rig {
  const transport = new fx.FakeTransport();
  let commandCounter = 0;
  let messageCounter = 0;
  const controller = new SessionSyncController({
    transport,
    ackThrottleMs: 60_000,
    timeouts: { connectMs: 100, openMs: 250, fetchMs: 250, commandMs: 250 },
    commandIdFactory: () => `cmd-${++commandCounter}`,
    clientMessageIdFactory: () => `cm-${++messageCounter}`,
    ...overrides,
  });
  rigs.push(controller);
  return { transport, controller };
}

afterEach(() => {
  while (rigs.length > 0) rigs.pop()!.dispose();
});

function flushTimers(): Promise<void> {
  return new Promise<void>((resolve) => setTimeout(resolve, 0));
}

async function waitFor(predicate: () => boolean, attempts = 100): Promise<void> {
  for (let attempt = 0; attempt < attempts; attempt += 1) {
    if (predicate()) return;
    await flushTimers();
  }
  throw new Error("timed out waiting for condition");
}

async function openWith(rig: Rig, frame: fx.ServerFrame): Promise<SessionViewModel> {
  const promise = rig.controller.openSession(SID);
  await waitFor(() => rig.transport.subscribers.length > 0);
  rig.transport.deliver(frame);
  return promise;
}

async function openSnapshot(
  rig: Rig,
  events: readonly fx.ConversationEvent[],
  hasOlder = false,
): Promise<SessionViewModel> {
  return openWith(
    rig,
    fx.snapshotFrame(SID, events, {
      fromSeq: events.length > 0 ? events[0]!.seq : 0n,
      toSeq: events.length > 0 ? events[events.length - 1]!.seq : 0n,
      hasOlder,
    }),
  );
}

function makeLog(seed: number, turnCount = 3): fx.ConversationEvent[] {
  return fx.randomEventLog(fx.mulberry32(seed), turnCount);
}

describe("SessionSyncController", () => {
  it("opens a cold session through replay events and folds the log", async () => {
    const rig = createRig();
    const log = makeLog(1);

    const vm = await openWith(rig, fx.eventsFrame(SID, log));

    expect(rig.transport.subscribers).toEqual([{ sessionId: SID, afterSeq: 0n }]);
    expect(rig.controller.phase).toBe("open");
    expect(rig.controller.eventStore!.getWindow()).toEqual(log);
    expect(vm).toEqual({
      ...foldSession(log, { sessionId: SID, hasOlder: false }),
      historyAvailable: false,
      hostOnline: false,
      pendingHistory: false,
    });
  });

  it("opens via snapshot and exposes hasOlder", async () => {
    const rig = createRig();
    const log = makeLog(2);

    const vm = await openSnapshot(rig, log.slice(4), true);

    expect(rig.controller.phase).toBe("open");
    expect(rig.controller.eventStore!.hasOlder).toBe(true);
    expect(vm.hasOlder).toBe(true);
    expect(vm.turns).toEqual(foldSession(log.slice(4), { hasOlder: true }).turns);
  });

  it("produces the same view model for snapshot and replay of the same events (property)", async () => {
    for (let seed = 1; seed <= 10; seed += 1) {
      const log = makeLog(seed, 2);

      const replayRig = createRig();
      const replayView = await openWith(replayRig, fx.eventsFrame(SID, log));

      const snapshotRig = createRig();
      const snapshotView = await openSnapshot(snapshotRig, log, false);

      expect(snapshotView).toEqual(replayView);
    }
  });

  it("appends live events after a snapshot and converges with a full fold", async () => {
    const rig = createRig();
    const log = makeLog(3);
    const split = Math.floor(log.length / 2);

    await openSnapshot(rig, log.slice(0, split), false);
    rig.transport.deliver(fx.eventsFrame(SID, log.slice(split)));

    expect(rig.controller.eventStore!.getWindow()).toEqual(log);
    expect(rig.controller.viewModel()).toEqual({
      ...foldSession(log, { sessionId: SID, hasOlder: false }),
      historyAvailable: false,
      hostOnline: false,
      pendingHistory: false,
    });
  });

  it("detects a seq hole, re-subscribes from the applied seq and heals on replay", async () => {
    const rig = createRig();
    const log = makeLog(4);
    await openSnapshot(rig, log.slice(0, 4), false);
    expect(rig.transport.subscribers).toHaveLength(1);

    // log[6] leaves a hole: log[4] is the next expected seq.
    rig.transport.deliver(fx.eventsFrame(SID, [log[6]!]));

    expect(rig.transport.subscribers).toHaveLength(2);
    expect(rig.transport.subscribers[1]).toEqual({ sessionId: SID, afterSeq: 4n });
    expect(rig.controller.eventStore!.lastSeq).toBe(4n);
    expect(rig.controller.getState().resyncCount).toBe(1);
    expect(rig.controller.phase).toBe("resyncing");

    rig.transport.deliver(fx.eventsFrame(SID, log.slice(4, 7)));
    expect(rig.controller.eventStore!.lastSeq).toBe(7n);
    expect(rig.controller.phase).toBe("open");
    expect(rig.controller.eventStore!.getWindow()).toEqual(log.slice(0, 7));
  });

  it("fetches older pages, updates hasOlder and stops at the explicit terminator", async () => {
    const rig = createRig();
    const log = makeLog(5, 3);
    const total = log.length;
    const lastStart = total - 4;

    await openSnapshot(rig, log.slice(lastStart), true);

    const firstPromise = rig.controller.loadOlder();
    await waitFor(() => rig.transport.fetches.length === 1);
    expect(rig.transport.fetches[0]).toEqual({
      sessionId: SID,
      beforeSeq: log[lastStart]!.seq,
      limit: 500,
      cursor: "",
    });
    rig.transport.deliver(fx.fetchResultFrame(SID, log.slice(total - 8, lastStart), true));
    const first = await firstPromise;
    expect(first).toEqual({ loaded: 4, hasOlder: true, limitReached: false });
    expect(rig.controller.eventStore!.earliestSeq).toBe(log[total - 8]!.seq);

    const secondPromise = rig.controller.loadOlder();
    await waitFor(() => rig.transport.fetches.length === 2);
    rig.transport.deliver(fx.fetchResultFrame(SID, log.slice(0, total - 8), false));
    const second = await secondPromise;
    expect(second.loaded).toBe(total - 8);
    expect(second.hasOlder).toBe(false);
    expect(rig.controller.eventStore!.getWindow()).toEqual(log);
    expect(rig.controller.getState().hasOlder).toBe(false);
  });

  it("waits for the last part of a multi-part older page before resolving", async () => {
    const rig = createRig();
    const log = makeLog(8);
    await openSnapshot(rig, log.slice(4), true);

    const pending = rig.controller.loadOlder();
    await waitFor(() => rig.transport.fetches.length === 1);
    // The first part is not the page terminator: Load earlier must not resolve
    // or report zero until `done` arrives.
    rig.transport.deliver(fx.fetchResultFrame(SID, log.slice(0, 2), false, { pageId: "p1", done: false }));
    let settled = false;
    void pending.then(() => {
      settled = true;
    });
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(settled).toBe(false);

    rig.transport.deliver(fx.fetchResultFrame(SID, log.slice(2, 4), false, { pageId: "p1", done: true }));
    const result = await pending;
    expect(result.loaded).toBe(4);
    expect(rig.controller.eventStore!.getWindow()).toEqual(log);
  });

  it("renders transient deltas and clears the overlay on a durable checkpoint", async () => {
    const rig = createRig();
    const base = [
      fx.turnStartEvent(1, 0, { turnId: "t1" }),
      fx.userMessageEvent(2, "go", { turnId: "t1", rpcId: "rpc-1" }),
      fx.stepStartEvent(3, 0, 0, { turnId: "t1", stepId: "s1" }),
    ];
    await openSnapshot(rig, base, true);

    rig.transport.deliver(fx.transientDeltaFrame(SID, [
      fx.assistantDeltaEvent(0, "hel", { turnId: "t1", stepId: "s1", messageId: "m1" }),
    ]));
    expect(rig.controller.viewModel().turns[0]!.assistantMessages[0]!.text).toBe("hel");
    // Transient frames must never move the durable read cursor.
    expect(rig.controller.viewModel().latestSeq).toBe(3);

    // The durable checkpoint carries the same text; the overlay is cleared and
    // the text is not duplicated.
    rig.transport.deliver(fx.eventsFrame(SID, [
      fx.assistantDeltaEvent(4, "hel", { turnId: "t1", stepId: "s1", messageId: "m1" }),
    ]));
    expect(rig.controller.viewModel().turns[0]!.assistantMessages[0]!.text).toBe("hel");
    expect(rig.controller.viewModel().latestSeq).toBe(4);

    rig.transport.deliver(fx.transientDeltaFrame(SID, [
      fx.assistantDeltaEvent(0, "lo", { turnId: "t1", stepId: "s1", messageId: "m1" }),
    ]));
    expect(rig.controller.viewModel().turns[0]!.assistantMessages[0]!.text).toBe("hello");

    // The settlement replaces the streamed text.
    rig.transport.deliver(fx.eventsFrame(SID, [
      fx.assistantMessageEvent(5, "hello", { turnId: "t1", stepId: "s1", messageId: "m1" }),
    ]));
    expect(rig.controller.viewModel().turns[0]!.assistantMessages[0]!.text).toBe("hello");
    expect(rig.controller.viewModel().turns[0]!.assistantMessages[0]!.status).toBe("settled");
  });

  it("throttles ack frames and only sends the highest read seq", async () => {
    const rig = createRig({ autoAck: false });
    const log = makeLog(6);
    await openSnapshot(rig, log, false);
    expect(rig.transport.acks).toHaveLength(0);

    rig.controller.markRead(2);
    rig.controller.markRead(3);
    expect(rig.transport.acks).toHaveLength(0);

    rig.controller.flushAck();
    expect(rig.transport.acks).toEqual([{ sessionId: SID, seq: 3n }]);

    rig.controller.markRead(1);
    rig.controller.flushAck();
    expect(rig.transport.acks).toHaveLength(1);

    rig.controller.markRead(log[log.length - 1]!.seq);
    rig.controller.flushAck();
    expect(rig.transport.acks[1]).toEqual({ sessionId: SID, seq: log[log.length - 1]!.seq });
  });

  it("resolves the optimistic user message when the durable rpc_id echo arrives", async () => {
    const rig = createRig({ autoAck: false });
    await openSnapshot(rig, [fx.turnStartEvent(1, 0, { turnId: "t" })], false);

    rig.controller.addOptimisticUserMessage(SID, { clientMessageId: "cm-opt", text: "hello there" });
    expect(rig.controller.optimisticMessages()).toHaveLength(1);
    let vm = rig.controller.viewModel();
    expect(vm.turns[0]!.userMessages).toHaveLength(1);
    expect(vm.turns[0]!.userMessages[0]!.text).toBe("hello there");

    rig.transport.deliver(
      fx.eventsFrame(SID, [
        fx.userMessageEvent(2, "hello there", { turnId: "t", rpcId: "cm-opt", clientMessageId: "cm-opt" }),
      ]),
    );

    expect(rig.controller.optimisticMessages()).toHaveLength(0);
    vm = rig.controller.viewModel();
    expect(vm.turns[0]!.userMessages).toHaveLength(1);
    expect(vm.turns[0]!.userMessages[0]!.text).toBe("hello there");
    expect(vm.turns[0]!.userMessages[0]!.rpcId).toBe("cm-opt");
  });

  it("sends commands through the outbox and settles on the terminal result", async () => {
    const rig = createRig({ autoAck: false });
    await openSnapshot(rig, [fx.turnStartEvent(1, 0, { turnId: "t" })], false);

    const send = rig.controller.sendMessage({ text: "hello", clientMessageId: "cm-1", commandId: "cmd-1" });
    expect(rig.transport.commands).toHaveLength(1);
    const command = rig.transport.commands[0]!;
    expect(command.commandId).toBe("cmd-1");
    expect(command.clientMessageId).toBe("cm-1");
    expect(command.command.case).toBe("sendMessage");
    if (command.command.case === "sendMessage") {
      expect(command.command.value.text).toBe("hello");
      expect(command.command.value.mode).toBe("queue");
    }
    expect(rig.controller.getOutboxEntry("cmd-1")?.state).toBe("sent");

    rig.transport.deliver(fx.commandResultFrame("cmd-1", "accepted"));
    expect(rig.controller.getOutboxEntry("cmd-1")?.state).toBe("accepted");

    rig.transport.deliver(fx.commandResultFrame("cmd-1", "succeeded", { clientMessageId: "cm-1" }));
    const result = await send;
    expect(result.state).toBe("succeeded");
    expect(rig.controller.getOutboxEntry("cmd-1")?.state).toBe("succeeded");
    // The optimistic row stays until the durable user/message echo lands.
    expect(rig.controller.optimisticMessages()).toHaveLength(1);

    rig.transport.deliver(
      fx.eventsFrame(SID, [fx.userMessageEvent(2, "hello", { turnId: "t", rpcId: "cm-1" })]),
    );
    expect(rig.controller.optimisticMessages()).toHaveLength(0);
    expect(rig.controller.viewModel().turns[0]!.userMessages).toHaveLength(1);
  });

  it("rejects failed commands and removes their optimistic echo", async () => {
    const rig = createRig({ autoAck: false });
    await openSnapshot(rig, [fx.turnStartEvent(1, 0, { turnId: "t" })], false);

    const send = rig.controller.sendMessage({ text: "nope", clientMessageId: "cm-2", commandId: "cmd-2" });
    rig.transport.deliver(
      fx.commandResultFrame("cmd-2", "failed", {
        errorCode: "host_offline",
        errorMessage: "host is offline",
      }),
    );

    await expect(send).rejects.toBeInstanceOf(RemoteProtocolError);
    expect(rig.controller.optimisticMessages()).toHaveLength(0);
    expect(rig.controller.getOutboxEntry("cmd-2")?.state).toBe("failed");
  });

  it("retries result_unknown commands with the same command_id", async () => {
    const rig = createRig({ autoAck: false });
    await openSnapshot(rig, [fx.turnStartEvent(1, 0, { turnId: "t" })], false);

    const send = rig.controller.sendMessage({ text: "maybe", clientMessageId: "cm-3", commandId: "cmd-3" });
    rig.transport.deliver(fx.commandResultFrame("cmd-3", "result_unknown"));
    const result = await send;
    expect(result.state).toBe("result_unknown");

    expect(rig.controller.retryCommand("cmd-3")).toBe(true);
    expect(rig.transport.commands).toHaveLength(2);
    expect(rig.transport.commands[0]!.commandId).toBe("cmd-3");
    expect(rig.transport.commands[1]!.commandId).toBe("cmd-3");
    expect(rig.controller.getOutboxEntry("cmd-3")?.attempts).toBe(2);
  });

  it("surfaces a command timeout but keeps the command for later retry", async () => {
    const rig = createRig({ autoAck: false, timeouts: { commandMs: 25 } });
    await openSnapshot(rig, [fx.turnStartEvent(1, 0, { turnId: "t" })], false);

    await expect(
      rig.controller.sendMessage({ text: "slow", clientMessageId: "cm-4", commandId: "cmd-4" }),
    ).rejects.toBeInstanceOf(SyncTimeoutError);
    expect(rig.controller.getOutboxEntry("cmd-4")?.state).toBe("uncertain");
    expect(rig.transport.commands).toHaveLength(1);
  });

  it("follows a server resync frame with a fresh snapshot subscription", async () => {
    const rig = createRig();
    const log = makeLog(7);
    await openSnapshot(rig, log.slice(0, 4), true);

    rig.transport.deliver(fx.resyncFrame(SID, 0n));
    expect(rig.transport.subscribers).toHaveLength(2);
    expect(rig.transport.subscribers[1]).toEqual({ sessionId: SID, afterSeq: 0n });

    rig.transport.deliver(
      fx.snapshotFrame(SID, log.slice(4), {
        fromSeq: log[4]!.seq,
        toSeq: log[log.length - 1]!.seq,
        hasOlder: true,
      }),
    );
    expect(rig.controller.phase).toBe("open");
    expect(rig.controller.eventStore!.getWindow()).toEqual(log.slice(4));
    expect(rig.controller.getState().resyncCount).toBe(1);
  });

  it("surfaces a resync timeout when the replay never arrives", async () => {
    const rig = createRig({ timeouts: { resyncMs: 30 } });
    const log = makeLog(9);
    await openSnapshot(rig, log.slice(0, 4), false);

    rig.transport.deliver(fx.eventsFrame(SID, [log[6]!]));
    expect(rig.controller.phase).toBe("resyncing");

    await waitFor(() => rig.controller.phase === "error", 400);
    expect(rig.controller.lastError).toBeInstanceOf(SyncTimeoutError);
  });

  it("resyncs after a reconnect instead of trusting the stale stream", async () => {
    const rig = createRig();
    const log = makeLog(8);
    await openSnapshot(rig, log.slice(0, 4), false);

    rig.transport.disconnect();
    await rig.transport.connect();
    await flushTimers();

    expect(rig.transport.subscribers).toHaveLength(2);
    expect(rig.transport.subscribers[1]).toEqual({ sessionId: SID, afterSeq: 4n });

    rig.transport.deliver(fx.eventsFrame(SID, log.slice(4)));
    expect(rig.controller.phase).toBe("open");
    expect(rig.controller.eventStore!.getWindow()).toEqual(log);
  });

  it("rejects a protocol mismatch from hello and surfaces it", async () => {
    const rig = createRig();
    rig.transport.deliver(fx.helloFrame("v1"));

    await expect(rig.controller.openSession(SID)).rejects.toBeInstanceOf(ProtocolMismatch);
    expect(rig.controller.lastError).toBeInstanceOf(ProtocolMismatch);
  });

  it("accepts a matching hello version", async () => {
    const rig = createRig();
    rig.transport.deliver(fx.helloFrame("v2"));
    const vm = await openSnapshot(rig, [fx.turnStartEvent(1, 0, { turnId: "t" })], false);
    expect(vm.turns).toHaveLength(1);
    expect(rig.controller.hello?.protocolVersion).toBe("v2");
  });

  it("times out an open when the server never answers", async () => {
    const rig = createRig({ timeouts: { openMs: 25 } });
    await expect(rig.controller.openSession(SID)).rejects.toBeInstanceOf(SyncTimeoutError);
    expect(rig.controller.phase).toBe("error");
    expect(rig.controller.lastError).toBeInstanceOf(SyncTimeoutError);
  });

  it("requires an open session for commands and older pages", async () => {
    const rig = createRig();
    await expect(rig.controller.loadOlder()).rejects.toBeInstanceOf(NoOpenSessionError);
    await expect(rig.controller.sendMessage({ text: "x" })).rejects.toBeInstanceOf(NoOpenSessionError);
    expect(() => rig.controller.addOptimisticUserMessage(SID, { text: "x" })).toThrow(NoOpenSessionError);
  });

  it("uses a newer runtime frame for the view model runtime", async () => {
    const rig = createRig({ autoAck: false });
    const events = [fx.turnStartEvent(1, 0, { turnId: "t" })];
    const runtime = create(RuntimeStatusFrameSchema, {
      sessionId: SID,
      turnId: "t",
      state: "waiting_input",
      reason: "question pending",
      updatedAtUnixMs: BigInt(fx.TEST_TS_BASE + 10_000),
      source: "connector",
    });

    const vm = await openWith(rig, fx.snapshotFrame(SID, events, { runtime }));
    expect(vm.runtime.state).toBe("waiting_input");
    expect(vm.runtime.reason).toBe("question pending");
    expect(vm.runtime.source).toBe("frame");
  });

  it("closes the session and releases the log", async () => {
    const rig = createRig();
    await openSnapshot(rig, [fx.turnStartEvent(1, 0, { turnId: "t" })], false);
    rig.controller.closeSession();

    expect(rig.transport.unsubscribes).toEqual([SID]);
    expect(rig.controller.sessionId).toBeNull();
    expect(rig.controller.eventStore).toBeNull();
    expect(rig.controller.phase).toBe("idle");
  });
});

describe("SessionSyncController queue snapshot fallback", () => {
  it("seeds the queue from a snapshot frame and lets new queue_state events win", async () => {
    const rig = createRig();
    const queue = fx.queueSnapshot(SID, 2, ["seed-item"]);
    const log = makeLog(1);
    const vm = await openSnapshotWithQueue(rig, log, queue);
    expect(vm.queue?.revision).toBe(2);
    expect(vm.queue?.items.map((item) => item.itemId)).toEqual(["seed-item"]);

    // The eventized queue mutation arrives live and must override the seed.
    const nextSeq = Number(log[log.length - 1]!.seq) + 1;
    rig.transport.deliver(fx.eventsFrame(SID, [fx.queueStateEvent(nextSeq, 3, { itemIds: ["live-item"] })]));
    const live = rig.controller.viewModel();
    expect(live.queue?.revision).toBe(3);
    expect(live.queue?.items.map((item) => item.itemId)).toEqual(["live-item"]);
  });
});

async function openSnapshotWithQueue(
  rig: Rig,
  log: readonly fx.ConversationEvent[],
  queue: ReturnType<typeof fx.queueSnapshot>,
): Promise<SessionViewModel> {
  const promise = rig.controller.openSession(SID);
  await waitFor(() => rig.transport.subscribers.length > 0);
  rig.transport.deliver(fx.snapshotFrame(SID, log, { queue }));
  return promise;
}

describe("SessionSyncController view cache and transient coalescing", () => {
  it("caches the folded view model until a fold input changes", async () => {
    const rig = createRig({ autoAck: false });
    const log = makeLog(11, 2);
    await openSnapshot(rig, log.slice(0, 4), true);

    const first = rig.controller.viewModel();
    expect(rig.controller.viewModel()).toBe(first);
    // Reading/acking does not change the fold input.
    rig.controller.markRead();
    expect(rig.controller.viewModel()).toBe(first);

    rig.transport.deliver(fx.eventsFrame(SID, log.slice(4, 6)));
    const second = rig.controller.viewModel();
    expect(second).not.toBe(first);
    expect(second.latestSeq).toBe(Number(log[5]!.seq));
    expect(rig.controller.viewModel()).toBe(second);

    rig.controller.addOptimisticUserMessage(SID, { clientMessageId: "cm-cache", text: "pending" });
    const third = rig.controller.viewModel();
    expect(third).not.toBe(second);
    expect(rig.controller.viewModel()).toBe(third);

    rig.controller.removeOptimisticUserMessage("cm-cache");
    const fourth = rig.controller.viewModel();
    expect(fourth).not.toBe(third);
    expect(rig.controller.viewModel()).toBe(fourth);
  });

  it("invalidates the cached view when a failed command drops the optimistic echo", async () => {
    const rig = createRig({ autoAck: false });
    await openSnapshot(rig, [fx.turnStartEvent(1, 0, { turnId: "t" })], false);

    const send = rig.controller.sendMessage({
      text: "will fail",
      clientMessageId: "cm-fail",
      commandId: "cmd-fail",
    });
    // Adding the optimistic echo cached a view containing the user bubble.
    expect(rig.controller.viewModel().turns[0]!.userMessages).toHaveLength(1);

    rig.transport.deliver(
      fx.commandResultFrame("cmd-fail", "failed", { errorCode: "host_offline", errorMessage: "offline" }),
    );
    await expect(send).rejects.toBeInstanceOf(RemoteProtocolError);
    expect(rig.controller.optimisticMessages()).toHaveLength(0);
    // The cached view must not keep the removed optimistic bubble.
    expect(rig.controller.viewModel().turns[0]!.userMessages).toHaveLength(0);
  });

  it("invalidates the cached view when an empty snapshot replaces a non-empty window", async () => {
    const rig = createRig({ autoAck: false });
    await openSnapshot(rig, makeLog(3, 1), true);
    const before = rig.controller.viewModel();
    expect(before.turns.length).toBeGreaterThan(0);

    rig.transport.deliver(fx.snapshotFrame(SID, [], { fromSeq: 0n, toSeq: 0n, hasOlder: false }));
    const after = rig.controller.viewModel();
    expect(after).not.toBe(before);
    expect(after.turns).toHaveLength(0);
    expect(after.latestSeq).toBe(0);
    expect(rig.controller.eventStore!.hasOlder).toBe(false);
  });

  it("coalesces transient deltas and flushes immediately on durable events (fake timers)", async () => {
    vi.useFakeTimers();
    try {
      const rig = createRig({ autoAck: false, transientEmitMs: 33 });
      const base = [
        fx.turnStartEvent(1, 0, { turnId: "t1" }),
        fx.userMessageEvent(2, "go", { turnId: "t1", rpcId: "rpc-1" }),
        fx.stepStartEvent(3, 0, 0, { turnId: "t1", stepId: "s1" }),
      ];
      const opening = rig.controller.openSession(SID);
      await vi.advanceTimersByTimeAsync(0);
      rig.transport.deliver(
        fx.snapshotFrame(SID, base, {
          fromSeq: base[0]!.seq,
          toSeq: base[base.length - 1]!.seq,
          hasOlder: true,
        }),
      );
      await opening;

      let emits = 0;
      rig.controller.subscribe(() => {
        emits += 1;
      });
      rig.transport.deliver(
        fx.transientDeltaFrame(SID, [
          fx.assistantDeltaEvent(1, "hel", { turnId: "t1", stepId: "s1", messageId: "m1" }),
        ]),
      );
      rig.transport.deliver(
        fx.transientDeltaFrame(SID, [
          fx.assistantDeltaEvent(2, "lo", { turnId: "t1", stepId: "s1", messageId: "m1" }),
        ]),
      );
      // The view reflects both chunks immediately, but subscribers wait for
      // the coalescing window instead of folding once per delta.
      expect(rig.controller.viewModel().turns[0]!.assistantMessages[0]!.text).toBe("hello");
      expect(emits).toBe(0);
      await vi.advanceTimersByTimeAsync(32);
      expect(emits).toBe(0);
      await vi.advanceTimersByTimeAsync(1);
      expect(emits).toBe(1);
      expect(rig.controller.viewModel().turns[0]!.assistantMessages[0]!.text).toBe("hello");

      // A durable checkpoint flushes the pending transient overlay immediately
      // and cancels the scheduled emission (no duplicate notification).
      rig.transport.deliver(
        fx.transientDeltaFrame(SID, [
          fx.assistantDeltaEvent(3, "!", { turnId: "t1", stepId: "s1", messageId: "m1" }),
        ]),
      );
      rig.transport.deliver(
        fx.eventsFrame(SID, [
          fx.assistantMessageEvent(4, "hello!", { turnId: "t1", stepId: "s1", messageId: "m1" }),
        ]),
      );
      expect(emits).toBe(2);
      expect(rig.controller.viewModel().turns[0]!.assistantMessages[0]!.text).toBe("hello!");
      await vi.advanceTimersByTimeAsync(100);
      expect(emits).toBe(2);
    } finally {
      vi.useRealTimers();
    }
  });

  it("cancels a pending transient emission on close", async () => {
    vi.useFakeTimers();
    try {
      const rig = createRig({ autoAck: false, transientEmitMs: 33 });
      const base = [fx.turnStartEvent(1, 0, { turnId: "t1" })];
      const opening = rig.controller.openSession(SID);
      await vi.advanceTimersByTimeAsync(0);
      rig.transport.deliver(
        fx.snapshotFrame(SID, base, { fromSeq: 1n, toSeq: 1n, hasOlder: true }),
      );
      await opening;
      let emits = 0;
      rig.controller.subscribe(() => {
        emits += 1;
      });
      rig.transport.deliver(
        fx.transientDeltaFrame(SID, [
          fx.assistantDeltaEvent(0, "x", { turnId: "t1", stepId: "s1", messageId: "m1" }),
        ]),
      );
      expect(emits).toBe(0);
      rig.controller.closeSession();
      expect(emits).toBe(1);
      await vi.advanceTimersByTimeAsync(100);
      expect(emits).toBe(1);
    } finally {
      vi.useRealTimers();
    }
  });
});
