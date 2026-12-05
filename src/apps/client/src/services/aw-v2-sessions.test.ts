// Behavioural tests for the protocol-v2 `sessions` projection.
//
// The shared WTP v2 connection is replaced by client-core's `FakeTransport`
// (`testFixtures.ts`) and the REST side by a structural fake `AwClient`, so the
// real controller registry, command correlation, fold, dsh-mapping and the DSH
// face logic all run without a browser or a network.

import { afterEach, describe, expect, it } from "vitest";
import { create } from "@bufbuild/protobuf";
import {
  ConversationEventSchema,
  EventBodySchema,
  NoticeCreatedSchema,
  NoticeOptionSchema,
} from "@waystation/protocol-bindings/v2/conversation";
import * as fx from "../../../../packages/client-core/src/v2/testFixtures";
import { createAwV2Client, type AwV2Client } from "./aw-v2-client";
import {
  createAwSessionsV2,
  type AwForwardedNotice,
  type AwForwardedNoticeClosed,
  type AwV2SessionsOptions,
} from "./aw-v2-sessions";
import { setActiveSession } from "../session-selection";
import type { AwSessionsService, SessionFace, SessionReference } from "./aw-sessions-contract";
import type {
  AwClient,
  AwHost,
  AwNotice,
  AwQueueSnapshot,
  AwSessionRow,
} from "./aw-client";

const SESSION_ID = "sess-1";

/* -------------------------------------------------------------------------- */
/* Fixtures                                                                   */
/* -------------------------------------------------------------------------- */

function row(overrides: Partial<AwSessionRow> = {}): AwSessionRow {
  return {
    id: SESSION_ID,
    title: "Fix the flaky test",
    cwd: "/work/repo",
    harness: "dsh",
    host: "host-1",
    hostName: "WK-HOME",
    harnessId: "harness-dsh",
    nativeId: "native-1",
    running: false,
    unread: 3,
    updatedAt: Date.parse("2026-11-29T10:00:00Z"),
    latestSeq: 6,
    lastReadSeq: 2,
    capabilities: {
      create: true,
      send: true,
      interrupt: true,
      steer: true,
      selection: true,
      attachments: true,
    },
    model: "gpt-5",
    reasoningEffort: "medium",
    permissionMode: "default",
    catalogRevision: "cat-1",
    ...overrides,
  };
}

function hosts(): AwHost[] {
  return [
    {
      id: "host-1",
      name: "WK-HOME",
      hostname: "wk-home",
      platform: "windows",
      online: true,
      harnesses: [
        {
          id: "harness-dsh",
          kind: "dsh",
          displayName: "DSH",
          enabled: true,
          capabilities: ["create", "send", "interrupt", "selection"],
          catalog: { revision: "cat-42", defaults: { model: "gpt-5" } },
        },
      ],
    },
  ];
}

/** turn/start, user/message, step/start, assistant/message, step/end, turn/end. */
function closedTurnEvents(startSeq = 1, turnIndex = 0): fx.ConversationEvent[] {
  const turnId = `turn-${turnIndex}`;
  return [
    fx.turnStartEvent(startSeq, turnIndex, { turnId }),
    fx.userMessageEvent(startSeq + 1, "hello", { turnId, clientMessageId: `cm-${turnIndex}` }),
    fx.stepStartEvent(startSeq + 2, turnIndex, 0, { turnId }),
    fx.assistantMessageEvent(startSeq + 3, "hi there", { turnId, messageId: `m-${turnIndex}` }),
    fx.stepEndEvent(startSeq + 4, turnIndex, 0, { turnId }),
    fx.turnEndEvent(startSeq + 5, turnIndex, "completed", { turnId }),
  ];
}

/**
 * One giant streaming turn: prompt + many assistant/delta events + settlement.
 * Streaming turns in the production session hold thousands of delta events, far
 * more than one 500-event fetch page, so a page starts mid-turn.
 */
function giantTurnEvents(turnIndex: number, deltaCount: number, seqStart = 1): fx.ConversationEvent[] {
  const turnId = `turn-giant-${turnIndex}`;
  const messageId = `m-giant-${turnIndex}`;
  const events: fx.ConversationEvent[] = [
    fx.turnStartEvent(seqStart, turnIndex, { turnId }),
    fx.userMessageEvent(seqStart + 1, `prompt ${turnIndex}`, { turnId, clientMessageId: `cm-giant-${turnIndex}` }),
  ];
  for (let index = 0; index < deltaCount; index += 1) {
    events.push(fx.assistantDeltaEvent(seqStart + 2 + index, `chunk ${index}`, { turnId, messageId }));
  }
  events.push(fx.assistantMessageEvent(seqStart + 2 + deltaCount, `answer ${turnIndex}`, { turnId, messageId }));
  events.push(fx.turnEndEvent(seqStart + 3 + deltaCount, turnIndex, "completed", { turnId }));
  return events;
}

/* -------------------------------------------------------------------------- */
/* Fake REST client                                                           */
/* -------------------------------------------------------------------------- */

/**
 * `notice_created` for a DSH question notice. The shared fixture hardcodes
 * `detailsJson: "{}"`, so this local builder carries the adapter payload
 * (`details.questions`) the question sheet renders.
 */
function questionNoticeEvent(
  seq: number,
  noticeId: string,
  details: Record<string, unknown>,
  options: { revision?: number; title?: string; turnId?: string } = {},
): fx.ConversationEvent {
  return create(ConversationEventSchema, {
    eventId: `question-notice#${seq}`,
    seq: BigInt(seq),
    tsUnixMs: BigInt(fx.TEST_TS_BASE + seq),
    type: "notice_created",
    body: create(EventBodySchema, {
      event: {
        case: "noticeCreated",
        value: create(NoticeCreatedSchema, {
          noticeId,
          revision: BigInt(options.revision ?? 1),
          kind: "question",
          title: options.title ?? "需要你的确认",
          body: "请选择清理范围",
          options: [create(NoticeOptionSchema, { optionId: "submit", label: "提交", kind: "primary" })],
          detailsJson: JSON.stringify(details),
          expiresAtUnixMs: 0n,
        }),
      },
    }),
    turnId: options.turnId ?? "",
    stepId: "",
    messageId: "",
    attemptId: "",
    callId: "",
    clientMessageId: "",
    sourceOrdinal: "",
    synthetic: false,
    ignorable: false,
  });
}

class FakeAwClient implements AwClient {
  rows: AwSessionRow[] = [];
  hostsValue: AwHost[] = hosts();
  reads: Array<{ id: string; seq: number }> = [];
  queue: AwQueueSnapshot = { sessionId: SESSION_ID, revision: 1, items: [] };

  async me(): Promise<{ id: string }> {
    return { id: "user-1" };
  }

  createTarget: { hostId: string; harnessId?: string } | undefined;

  selectHost(hostId: string, harnessId?: string): void {
    this.createTarget = { hostId, ...(harnessId ? { harnessId } : {}) };
  }

  selectedHost(): { hostId: string; harnessId?: string } | undefined {
    return this.createTarget;
  }

  supports(_capability: string): boolean {
    return true;
  }

  async listSessions(): Promise<AwSessionRow[]> {
    return this.rows;
  }

  async refreshSessions(): Promise<AwSessionRow[]> {
    return this.rows;
  }

  async markRead(id: string, seq: number): Promise<void> {
    this.reads.push({ id, seq });
  }

  async uploadAsset(): Promise<never> {
    throw new Error("uploads go through remote.fileUploads in the fused client");
  }

  assetReads: string[] = [];

  async readAsset(assetId: string): Promise<{ mime: string; bytes: Uint8Array }> {
    this.assetReads.push(assetId);
    return { mime: "image/png", bytes: new Uint8Array([1, 2, 3]) };
  }

  async archiveSession(): Promise<void> {
    return Promise.resolve();
  }

  async hosts(): Promise<AwHost[]> {
    return this.hostsValue;
  }

  async queueList(sessionId: string): Promise<AwQueueSnapshot> {
    return { ...this.queue, sessionId };
  }

  queueSnapshot(sessionId: string): AwQueueSnapshot | undefined {
    return sessionId === this.queue.sessionId ? this.queue : undefined;
  }
}

/* -------------------------------------------------------------------------- */
/* Harness                                                                    */
/* -------------------------------------------------------------------------- */

type TestSessions = Omit<AwSessionsService, "decideNotice"> & {
  decideNotice(noticeId: string, optionId: string, revision: number, responseJson?: string): Promise<void>;
  dispose(): void;
  selectionFor(sessionId: string): {
    model: string;
    reasoningEffort: string;
    permissionMode: string;
    available: boolean;
  } | undefined;
  setSelection(
    sessionId: string,
    selection: { model?: string; reasoningEffort?: string; permissionMode?: string },
  ): Promise<{ ok: boolean; error?: { code: string } }>;
  sessionTargetId(sessionId: string): string | null;
};

interface TestContext {
  client: FakeAwClient;
  transport: fx.FakeTransport;
  v2: AwV2Client;
  sessions: TestSessions;
  notices: AwForwardedNotice[];
  resolvedNotices: AwForwardedNoticeClosed[];
}

const contexts: TestContext[] = [];

function setup(options: { rows?: AwSessionRow[]; hosts?: AwHost[]; sessions?: AwV2SessionsOptions } = {}): TestContext {
  const client = new FakeAwClient();
  client.rows = options.rows ?? [row()];
  client.hostsValue = options.hosts ?? hosts();
  const transport = new fx.FakeTransport();
  const v2 = createAwV2Client(client, {
    transport,
    deviceId: "test-device",
    acceptTimeoutMs: 300,
    controller: { timeouts: { commandMs: 5_000, openMs: 2_000, fetchMs: 2_000 } },
  });
  const notices: AwForwardedNotice[] = [];
  const resolvedNotices: AwForwardedNoticeClosed[] = [];
  const sessions = createAwSessionsV2(client, {
    v2Client: v2,
    onNotice: (notice) => notices.push(notice),
    onNoticeResolved: (notice) => resolvedNotices.push(notice),
    readThrottleMs: 0,
    ...(options.sessions ?? {}),
  }) as unknown as TestSessions;
  const context: TestContext = { client, transport, v2, sessions, notices, resolvedNotices };
  contexts.push(context);
  return context;
}

afterEach(() => {
  setActiveSession(null);
  for (const context of contexts.splice(0, contexts.length)) context.sessions.dispose();
});

async function waitFor(check: () => boolean, timeoutMs = 3_000): Promise<void> {
  const start = Date.now();
  while (!check()) {
    if (Date.now() - start > timeoutMs) throw new Error("waitFor timeout");
    await new Promise((resolve) => setTimeout(resolve, 5));
  }
}

/** Retain + deliver a snapshot so the face finishes opening. */
async function openWith(
  context: TestContext,
  events: fx.ConversationEvent[],
  options: { hasOlder?: boolean } = {},
): Promise<SessionReference> {
  const reference = context.sessions.retain(SESSION_ID, { source: "test" });
  await waitFor(() => context.transport.subscribers.some((entry) => entry.sessionId === SESSION_ID));
  context.transport.deliver(
    fx.snapshotFrame(SESSION_ID, events, {
      hasOlder: options.hasOlder ?? false,
    }),
  );
  await reference.ready;
  return reference;
}

function faceOf(reference: SessionReference): SessionFace {
  return reference.binding.session;
}

/* -------------------------------------------------------------------------- */
/* Catalog projection                                                         */
/* -------------------------------------------------------------------------- */

describe("v2 list projection", () => {
  it("projects REST rows into the DSH list shape and drops archived sessions", async () => {
    const context = setup({
      rows: [row(), row({ id: "sess-archived", title: "Old", archived: true })],
    });
    await context.sessions.refresh();

    const list = context.sessions.list.getSnapshot();
    expect(list.phase).toBe("ready");
    expect(list.ids).toEqual([SESSION_ID]);
    const projected = list.byId[SESSION_ID];
    expect(projected).toBeDefined();
    expect(projected).toMatchObject({
      id: SESSION_ID,
      title: "Fix the flaky test",
      displayTitle: "Fix the flaky test",
      cwd: "/work/repo",
      running: false,
      blank: false,
      updatedAt: Date.parse("2026-11-29T10:00:00Z"),
      retainedBy: {},
    });
    expect(projected?.projectionValues).toMatchObject({
      harness: "dsh",
      host: "WK-HOME",
      unread: 3,
      hostId: "host-1",
      harnessId: "harness-dsh",
      cwd: "/work/repo",
      nativeId: "native-1",
      model: "gpt-5",
      reasoningEffort: "medium",
      permissionMode: "default",
    });
  });

  it("tracks reference counts and retainedBy sources", async () => {
    const context = setup();
    await context.sessions.refresh();
    const reference = context.sessions.retain(SESSION_ID, { source: "sidebar" });
    expect(context.sessions.retainInfo(SESSION_ID).getSnapshot()).toMatchObject({
      referenceCount: 1,
      retainedBy: { sidebar: 1 },
    });
    reference.release();
    expect(context.sessions.retainInfo(SESSION_ID).getSnapshot()).toMatchObject({
      referenceCount: 0,
      retainedBy: {},
    });
  });
});

/* -------------------------------------------------------------------------- */
/* Open + DSH event window                                                    */
/* -------------------------------------------------------------------------- */

describe("v2 session open", () => {
  it("folds a snapshot into the stock DSH event sequence", async () => {
    const context = setup();
    await context.sessions.refresh();
    const reference = await openWith(context, closedTurnEvents(), { hasOlder: true });

    const window = reference.binding.eventSource.getSnapshot();
    expect(window.entries.map((entry) => entry.event.type)).toEqual([
      "turn/start",
      "user/message",
      "step/start",
      "assistant/message",
      "step/end",
      "turn/end",
    ]);
    expect(window.hasMore).toBe(true);
    expect(window.revision).toBeGreaterThan(0);
    expect(faceOf(reference).getSnapshot()).toMatchObject({
      sessionId: SESSION_ID,
      openState: "open",
      blank: false,
      running: false,
      hasMore: true,
    });
    // The read cursor is advanced over REST once the window is applied.
    setActiveSession(SESSION_ID);
    await waitFor(() => context.client.reads.length > 0);
    expect(context.client.reads[0]).toMatchObject({ id: SESSION_ID, seq: 6 });
  });

  it("does not let a stale REST running row undo a settled event stream", async () => {
    const context = setup();
    await context.sessions.refresh();
    const reference = await openWith(context, closedTurnEvents());
    expect(faceOf(reference).getSnapshot().running).toBe(false);

    // A list refresh can return a row polled one tick before the turn settled
    // (Host runtime still reports running). An opened window already folded the
    // turn/end, so the stale catalog flag must not put the composer back in Stop.
    context.client.rows = [row({ running: true })];
    await context.sessions.refresh();
    expect(faceOf(reference).getSnapshot().running).toBe(false);

    // A not-yet-opened session still adopts the catalog flag optimistically.
    const second = context.sessions.retain("sess-2", { source: "test" });
    context.client.rows = [row({ running: true }), row({ id: "sess-2", running: true })];
    await context.sessions.refresh();
    expect(faceOf(second).getSnapshot().running).toBe(true);
  });

  it("keeps background sessions unread until they become active", async () => {
    const context = setup();
    await context.sessions.refresh();
    setActiveSession("some-other-session");
    const reference = await openWith(context, closedTurnEvents(), { hasOlder: false });
    // The window opened while another session was active: no read cursor write.
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(context.client.reads).toHaveLength(0);
    expect(context.sessions.list.getSnapshot().byId[SESSION_ID]?.projectionValues.unread).toBe(3);

    // Activating the session flushes the pending read and clears the marker.
    setActiveSession(SESSION_ID);
    await waitFor(() => context.client.reads.length > 0);
    await waitFor(() => context.sessions.list.getSnapshot().byId[SESSION_ID]?.projectionValues.unread === 0);
    expect(reference.binding.session.getSnapshot().openState).toBe("open");
  });

  it("leaves the loading state when a pushed snapshot clears pendingHistory", async () => {
    const context = setup();
    await context.sessions.refresh();
    const reference = context.sessions.retain(SESSION_ID, { source: "test" });
    await waitFor(() => context.transport.subscribers.some((entry) => entry.sessionId === SESSION_ID));
    context.transport.deliver(fx.snapshotFrame(SESSION_ID, [], { pending: true }));
    await reference.ready;
    expect(faceOf(reference).getSnapshot().openState).toBe("loading");

    // The Host finished materializing and has nothing to show (a stale native
    // session): the pending flag clears, so the face must stop loading.
    context.transport.deliver(fx.snapshotFrame(SESSION_ID, [], { pending: false }));
    await waitFor(() => faceOf(reference).getSnapshot().openState === "open");
  });

  it("surfaces a transport failure as an open error instead of hanging", async () => {
    const context = setup();
    await context.sessions.refresh();
    context.transport.connectError = new Error("realtime offline");
    const reference = context.sessions.retain(SESSION_ID, { source: "test" });
    await reference.ready;
    const snapshot = faceOf(reference).getSnapshot();
    expect(snapshot.openState).toBe("error");
    expect(snapshot.openError?.message ?? "").toContain("offline");
  });
});

/* -------------------------------------------------------------------------- */
/* Commands                                                                   */
/* -------------------------------------------------------------------------- */

describe("v2 prompt commands", () => {
  it("sends a stable command_id / client_message_id and resolves on acceptance", async () => {
    const context = setup();
    await context.sessions.refresh();
    const reference = await openWith(context, closedTurnEvents());
    const session = faceOf(reference);

    const submission = session.beginSubmission({ text: "next question" });
    const prompt = session.prompt([{ type: "text", text: "next question" }], "queue", undefined, submission.requestId);
    await waitFor(() => context.transport.commands.length === 1);
    const command = context.transport.commands[0]!;
    expect(command.command.case).toBe("sendMessage");
    expect(command.commandId).toBe(`cmd_${submission.requestId}`);
    expect(command.clientMessageId).toBe(submission.requestId);
    if (command.command.case !== "sendMessage") throw new Error("expected sendMessage");
    expect(command.command.value.text).toBe("next question");
    expect(command.command.value.mode).toBe("queue");

    context.transport.deliver(
      fx.commandResultFrame(command.commandId, "accepted", { clientMessageId: submission.requestId }),
    );
    await expect(prompt).resolves.toEqual({ ok: true, value: { accepted: true } });
    // A retry of the same submission reuses the same command id.
    const retry = session.prompt([{ type: "text", text: "next question" }], "queue", undefined, submission.requestId);
    await waitFor(() => context.transport.commands.length === 2);
    expect(context.transport.commands[1]!.commandId).toBe(`cmd_${submission.requestId}`);
    expect(context.transport.commands[1]!.clientMessageId).toBe(submission.requestId);
    context.transport.deliver(fx.commandResultFrame(command.commandId, "succeeded"));
    await expect(retry).resolves.toEqual({ ok: true, value: { accepted: true } });
  });

  it("surfaces a rejected command on the face and returns a remote failure", async () => {
    const context = setup();
    await context.sessions.refresh();
    const reference = await openWith(context, closedTurnEvents());
    const session = faceOf(reference);

    const submission = session.beginSubmission({ text: "drop me" });
    const prompt = session.prompt([{ type: "text", text: "drop me" }], "queue", undefined, submission.requestId);
    await waitFor(() => context.transport.commands.length === 1);
    const commandId = context.transport.commands[0]!.commandId;
    context.transport.deliver(
      fx.commandResultFrame(commandId, "failed", {
        errorCode: "host_offline",
        errorMessage: "host went offline",
      }),
    );
    const result = await prompt;
    expect(result.ok).toBe(false);
    if (result.ok) throw new Error("expected failure");
    expect(result.error.code).toBe("host_offline");
    expect(session.getSnapshot().promptError?.error.code).toBe("host_offline");
  });

  it("fails honestly when the realtime connection is offline", async () => {
    const context = setup();
    await context.sessions.refresh();
    const reference = await openWith(context, closedTurnEvents());
    const session = faceOf(reference);
    context.transport.disconnect();

    const result = await session.prompt([{ type: "text", text: "offline send" }], "queue");
    expect(result.ok).toBe(false);
    if (result.ok) throw new Error("expected failure");
    expect(result.error.code).toBe("command_accept_timeout");
  });

  it("sends image attachments by AW asset id instead of dropping them", async () => {
    const context = setup();
    await context.sessions.refresh();
    const reference = await openWith(context, closedTurnEvents());
    const session = faceOf(reference);
    const submission = session.beginSubmission({ text: "look at this", attachments: [{ attachmentId: "asset-1" }] });
    const prompt = session.prompt(
      [
        { type: "text", text: "look at this" },
        { type: "image", attachment: { attachmentId: "asset-1", mediaType: "image/png" } },
      ],
      "queue",
      undefined,
      submission.requestId,
    );
    await waitFor(() => context.transport.commands.length === 1);
    const command = context.transport.commands[0]!;
    expect(command.command.case).toBe("sendMessage");
    if (command.command.case !== "sendMessage") throw new Error("expected sendMessage");
    expect(command.command.value.attachmentIds).toEqual(["asset-1"]);
    expect(command.command.value.text).toBe("look at this");
    context.transport.deliver(fx.commandResultFrame(command.commandId, "accepted"));
    await expect(prompt).resolves.toEqual({ ok: true, value: { accepted: true } });
  });

  it("fails honestly when an attachment has no resolvable asset id", async () => {
    const context = setup();
    await context.sessions.refresh();
    const reference = await openWith(context, closedTurnEvents());
    const session = faceOf(reference);
    const result = await session.prompt([{ type: "image", data: "AAAA", mediaType: "image/png" }], "queue");
    expect(result.ok).toBe(false);
    if (result.ok) throw new Error("expected failure");
    expect(result.error.code).toBe("unsupported_capability");
    expect(context.transport.commands).toHaveLength(0);
  });

  it("reads attachment bytes through the REST asset adapter", async () => {
    const context = setup();
    await context.sessions.refresh();
    const reference = await openWith(context, closedTurnEvents());
    const session = faceOf(reference);
    const result = await session.readAttachment({ attachmentId: "asset-9", mediaType: "image/png" });
    expect(result.ok).toBe(true);
    if (!result.ok) throw new Error("expected bytes");
    expect(Array.from(result.value.data)).toEqual([1, 2, 3]);
    expect(context.client.assetReads).toEqual(["asset-9"]);
  });

  it("interrupts through the controller with an interrupt_session command", async () => {
    const context = setup();
    await context.sessions.refresh();
    const reference = await openWith(context, closedTurnEvents());
    const session = faceOf(reference);

    const cancelled = session.cancel();
    await waitFor(() => context.transport.commands.length === 1);
    const command = context.transport.commands[0]!;
    expect(command.command.case).toBe("interruptSession");
    context.transport.deliver(fx.commandResultFrame(command.commandId, "accepted"));
    await expect(cancelled).resolves.toEqual({ ok: true, value: { accepted: true } });
  });
});

/* -------------------------------------------------------------------------- */
/* Pagination                                                                 */
/* -------------------------------------------------------------------------- */

describe("v2 older pages", () => {
  it("uses the explicit fetch terminator and stops when has_more is false", async () => {
    const context = setup();
    await context.sessions.refresh();
    const lateTurn = closedTurnEvents(7, 2);
    const reference = await openWith(context, lateTurn, { hasOlder: true });
    const session = faceOf(reference);
    expect(reference.binding.eventSource.getSnapshot().hasMore).toBe(true);

    const older = closedTurnEvents(1, 1);
    const loading = session.loadOlder();
    await waitFor(() => context.transport.fetches.length === 1);
    expect(context.transport.fetches[0]).toMatchObject({ sessionId: SESSION_ID, beforeSeq: 7n });
    context.transport.deliver(fx.fetchResultFrame(SESSION_ID, older, false));
    await loading;

    const window = reference.binding.eventSource.getSnapshot();
    expect(window.hasMore).toBe(false);
    // Older history is delivered as a prepend, not a whole-window replace, so
    // stock view identities and the scroll anchor survive.
    expect(window.change.kind).toBe("prepend");
    expect(window.entries.length).toBe(12);
    // The earliest entry is now the older turn, not the tail.
    expect(window.entries[0]?.event.type).toBe("turn/start");
    expect((window.entries[0]?.event.data as { turn: number }).turn).toBe(1);
    expect((window.entries[6]?.event.data as { turn: number }).turn).toBe(2);

    await session.loadOlder();
    expect(context.transport.fetches).toHaveLength(1);
  });

  it("keeps paging until the window starts at a complete turn (giant streaming turn)", async () => {
    const context = setup();
    await context.sessions.refresh();
    const giant = giantTurnEvents(0, 20); // 24 events: seqs 1..24
    // First paint of a giant turn is trimmed to its tail: it starts mid-turn,
    // which rendered an answer without its prompt before the fix.
    const reference = await openWith(context, giant.slice(14), { hasOlder: true });
    const session = faceOf(reference);
    // The DSH mapping always synthesizes a turn/start entry, so the raw store is
    // the source of truth: this first paint starts mid-turn (delta at seq 15).
    expect(session.getSnapshot().hasMore).toBe(true);

    const loading = session.loadOlder();
    await waitFor(() => context.transport.fetches.length === 1);
    expect(context.transport.fetches[0]).toMatchObject({ beforeSeq: 15n });
    // A mid-turn page: ends at earliest-1 but does not begin with turn/start.
    context.transport.deliver(fx.fetchResultFrame(SESSION_ID, giant.slice(4, 14), true));
    await waitFor(() => context.transport.fetches.length === 2);
    expect(context.transport.fetches[1]).toMatchObject({ beforeSeq: 5n });
    context.transport.deliver(fx.fetchResultFrame(SESSION_ID, giant.slice(0, 4), false));
    await loading;

    const window = reference.binding.eventSource.getSnapshot();
    expect(context.transport.fetches).toHaveLength(2);
    expect(window.hasMore).toBe(false);
    // One click brought the whole turn, prompt included: the window now starts
    // at the turn/start of the giant turn.
    expect(window.entries[0]?.event.type).toBe("turn/start");
    expect(window.entries[1]?.event.type).toBe("user/message");
    expect(session.getSnapshot().loadingOlder).toBe(false);
  });

  it("retries once when a fetch returns an empty page while history remains", async () => {
    const context = setup();
    await context.sessions.refresh();
    const giant = giantTurnEvents(0, 20);
    const reference = await openWith(context, giant.slice(14), { hasOlder: true });
    const session = faceOf(reference);

    const loading = session.loadOlder();
    await waitFor(() => context.transport.fetches.length === 1);
    // Window-refresh/backfill race: empty page, has_more still true.
    context.transport.deliver(fx.fetchResultFrame(SESSION_ID, [], true));
    await waitFor(() => context.transport.fetches.length === 2, 5_000);
    expect(context.transport.fetches[1]).toMatchObject({ beforeSeq: 15n });
    context.transport.deliver(fx.fetchResultFrame(SESSION_ID, giant.slice(0, 14), false));
    await loading;

    const window = reference.binding.eventSource.getSnapshot();
    expect(window.hasMore).toBe(false);
    expect(window.entries[0]?.event.type).toBe("turn/start");
    expect(session.getSnapshot().loadingOlder).toBe(false);
  });
});

describe("session window memory hygiene", () => {
  it("frees the mapped event window when an idle session is unretained and refetches on re-open", async () => {
    const context = setup();
    await context.sessions.refresh();
    const reference = await openWith(context, closedTurnEvents(7, 2), { hasOlder: true });
    expect(reference.binding.eventSource.getSnapshot().entries.length).toBe(6);
    const row = context.sessions.list.getSnapshot().byId[SESSION_ID];
    expect(row?.retainedBy).toEqual({ test: 1 });

    // Switch away: the conversation unmounts and releases its reference.
    reference.release();
    await waitFor(() => reference.binding.eventSource.getSnapshot().entries.length === 0);
    expect(reference.binding.session.getSnapshot().hasMore).toBe(false);
    // Bookkeeping is preserved: the list row survives with no retention and the
    // session is not marked removed/running.
    const afterRelease = context.sessions.list.getSnapshot().byId[SESSION_ID];
    expect(afterRelease).toBeTruthy();
    expect(afterRelease?.retainedBy).toEqual({});
    expect(reference.binding.session.getSnapshot().removed).toBe(false);

    // Return: a cold open re-subscribes and republishes a coherent window.
    const again = context.sessions.retain(SESSION_ID, { source: "test-return" });
    await waitFor(() => context.transport.subscribers.length === 2);
    context.transport.deliver(fx.snapshotFrame(SESSION_ID, closedTurnEvents(7, 2), { hasOlder: true }));
    await again.ready;
    await waitFor(() => again.binding.eventSource.getSnapshot().entries.length === 6);
    expect(again.binding.eventSource.getSnapshot().hasMore).toBe(true);
    expect(again.binding.eventSource.getSnapshot().entries[0]?.event.type).toBe("turn/start");
    again.release();
  });

  it("keeps the mapped window while a turn is running and frees it once idle", async () => {
    const context = setup();
    await context.sessions.refresh();
    const reference = await openWith(context, closedTurnEvents(1, 0));
    const session = faceOf(reference);

    // Start a turn: the session is running, so switching away must keep the live
    // window (otherwise the background turn's state would be dropped).
    context.transport.deliver(fx.eventsFrame(SESSION_ID, [fx.turnStartEvent(7, 1, { turnId: "turn-running" })]));
    await waitFor(() => session.getSnapshot().running);
    reference.release();
    await new Promise((resolve) => setTimeout(resolve, 100));
    expect(reference.binding.eventSource.getSnapshot().entries.length).toBeGreaterThan(0);

    // The turn ends; the deferred release now frees the mapped window.
    context.transport.deliver(
      fx.eventsFrame(SESSION_ID, [fx.turnEndEvent(8, 1, "completed", { turnId: "turn-running" })]),
    );
    await waitFor(() => reference.binding.eventSource.getSnapshot().entries.length === 0);
    expect(session.getSnapshot().running).toBe(false);
  });
});

describe("v2 incremental window updates", () => {
  it("appends a live tail without replacing the whole window", async () => {
    const context = setup();
    await context.sessions.refresh();
    const reference = await openWith(context, closedTurnEvents(1, 0));
    const before = reference.binding.eventSource.getSnapshot();
    expect(before.entries.length).toBe(6);

    context.transport.deliver(fx.eventsFrame(SESSION_ID, closedTurnEvents(7, 1)));
    await waitFor(() => reference.binding.eventSource.getSnapshot().entries.length === 12);
    const after = reference.binding.eventSource.getSnapshot();
    expect(after.change.kind).toBe("append");
    expect(after.change.entries.length).toBe(6);
    // The prefix is the same object identity, so stock reducers can keep their
    // existing turn/context state and only append the new entries.
    expect(after.entries[0]).toBe(before.entries[0]);
  });
});

/* -------------------------------------------------------------------------- */
/* Notices                                                                    */
/* -------------------------------------------------------------------------- */

describe("v2 queue ordering", () => {
  it("enqueues a new send when the mailbox already has queued rows", async () => {
    const context = setup();
    await context.sessions.refresh();
    // Idle runtime, but one durable row is already queued for the next turn.
    const reference = await openWith(context, [
      fx.turnStartEvent(1, 0, { turnId: "turn-1" }),
      fx.userMessageEvent(2, "first", { turnId: "turn-1", clientMessageId: "cm-1" }),
      fx.turnEndEvent(3, 1, "completed", { turnId: "turn-1" }),
      fx.queueStateEvent(4, 1, { itemIds: ["queued-1"] }),
    ]);
    const face = faceOf(reference);
    await waitFor(() => face.getSnapshot().running === false);
    const client = context.client as unknown as {
      queueAdd?: (sessionId: string, input: { clientItemId: string }) => Promise<unknown>;
    };
    let queuedRequest = "";
    client.queueAdd = async (_sessionId: string, input: { clientItemId: string }) => {
      queuedRequest = input.clientItemId;
      return { id: "q-2", revision: 2, state: "queued" };
    };
    const submission = face.beginSubmission({ text: "second", mode: "queue" });
    const result = await face.prompt([{ type: "text", text: "second" }], "queue", undefined, submission.requestId);
    expect(result).toEqual({ ok: true, value: { accepted: true } });
    // The new send joined the durable mailbox instead of racing the dispatcher.
    expect(queuedRequest).toBe(submission.requestId);
    expect(context.transport.commands).toHaveLength(0);
    expect(face.getSnapshot().pendingSubmissions[0]).toMatchObject({ placement: "queued" });
  });
});

describe("v2 queue rejections", () => {
  it("shows a friendly toast when the queue is full", async () => {
    const context = setup();
    await context.sessions.refresh();
    const reference = await openWith(context, [
      fx.turnStartEvent(1, 0, { turnId: "turn-1" }),
      fx.userMessageEvent(2, "long task", { turnId: "turn-1", clientMessageId: "cm-long" }),
      fx.toolCallEvent(3, "bash", "{}", { turnId: "turn-1", stepId: "step-1", callId: "call-1" }),
    ]);
    const face = faceOf(reference);
    await waitFor(() => face.getSnapshot().running === true);
    (context.client as unknown as { queueAdd?: (sessionId: string) => Promise<unknown> }).queueAdd =
      async () => {
        throw Object.assign(new Error("the queue already has 20 pending items"), { code: "queue_full" });
      };
    const submission = face.beginSubmission({ text: "one more", mode: "queue" });
    const result = await face.prompt([{ type: "text", text: "one more" }], "queue", undefined, submission.requestId);
    expect(result.ok).toBe(false);
    expect(face.getSnapshot().promptError?.error.message ?? "").toContain("队列已满");
    expect(face.getSnapshot().promptError?.error.code).toBe("queue_full");
  });
});

describe("v2 queue steer race", () => {
  it("keeps the item queued when the turn ends before the steer request", async () => {
    const context = setup();
    await context.sessions.refresh();
    const reference = await openWith(context, [
      fx.turnStartEvent(1, 0, { turnId: "turn-1" }),
      fx.userMessageEvent(2, "long task", { turnId: "turn-1", clientMessageId: "cm-long" }),
      fx.toolCallEvent(3, "bash", "{}", { turnId: "turn-1", stepId: "step-1", callId: "call-1" }),
    ]);
    const face = faceOf(reference);
    await waitFor(() => face.getSnapshot().running === true);
    const client = context.client as unknown as {
      queueSteer?: (sessionId: string, itemId: string, revision: number) => Promise<unknown>;
      queueList?: (sessionId: string) => Promise<unknown>;
    };
    let refreshed = 0;
    const list = client.queueList;
    client.queueList = async (sessionId: string) => {
      refreshed += 1;
      return list === undefined ? undefined : list.call(context.client, sessionId);
    };
    client.queueSteer = async () => {
      throw Object.assign(new Error("the session has no active turn to steer"), {
        code: "session/not-running",
      });
    };
    // The row exists server-side (the dock only offers steer for durable rows).
    (context.client as unknown as { queue: { sessionId: string; revision: number; items: unknown[] } }).queue = {
      sessionId: SESSION_ID,
      revision: 2,
      items: [
        {
          id: "q-steer",
          sessionId: SESSION_ID,
          placement: "next-turn",
          state: "queued",
          revision: 2,
          clientItemId: "cm-steer",
          content: [{ type: "text", text: "steer me" }],
          createdAt: "",
          updatedAt: "",
        },
      ],
    };
    const result = await face.updateQueue("q-steer", { kind: "steer" });
    // Benign race: the message stays queued and dispatches as the next turn.
    expect(result).toEqual({ ok: true, value: { accepted: true } });
    expect(refreshed).toBeGreaterThan(0);
  });
});

describe("v2 durable host queue", () => {
  const openRunning = async () => {
    const context = setup();
    await context.sessions.refresh();
    const reference = await openWith(context, [
      fx.turnStartEvent(1, 0, { turnId: "turn-1" }),
      fx.userMessageEvent(2, "long task", { turnId: "turn-1", clientMessageId: "cm-long" }),
      fx.toolCallEvent(3, "bash", "{}", { turnId: "turn-1", stepId: "step-1", callId: "call-1" }),
    ]);
    const face = faceOf(reference);
    await waitFor(() => face.getSnapshot().running === true);
    return { context, face };
  };

  it("enqueues while running and keeps the placeholder until the queue row arrives", async () => {
    const { context, face } = await openRunning();
    const client = context.client as unknown as {
      queueAdd?: (sessionId: string, input: { clientItemId: string }) => Promise<unknown>;
    };
    client.queueAdd = async () => ({ id: "q1", revision: 1, state: "queued" });
    const submission = face.beginSubmission({ text: "queued while running", mode: "queue" });
    const result = await face.prompt(
      [{ type: "text", text: "queued while running" }],
      "queue",
      undefined,
      submission.requestId,
    );
    expect(result).toEqual({ ok: true, value: { accepted: true } });
    // The Host accepted the mailbox row: the placeholder stays (the queue dock
    // shows "sending") until the durable queue_state row replaces it.
    expect(face.getSnapshot().pendingSubmissions).toHaveLength(1);
    expect(face.getSnapshot().pendingSubmissions[0]).toMatchObject({ placement: "queued" });

    context.transport.deliver(
      fx.eventsFrame(SESSION_ID, [fx.queueStateEvent(4, 1, { itemIds: [submission.requestId] })]),
    );
    await waitFor(() => face.getSnapshot().pendingSubmissions.length === 0);
  });

  it("falls back to the harness-native queue when the server queue is disabled", async () => {
    const { context, face } = await openRunning();
    const client = context.client as unknown as { queueAdd?: (sessionId: string) => Promise<unknown> };
    client.queueAdd = async () => {
      throw Object.assign(new Error("host_queue_disabled: the durable host queue is disabled"), {
        code: "host_queue_disabled",
      });
    };
    const submission = face.beginSubmission({ text: "legacy queue send", mode: "queue" });
    const pending = face.prompt(
      [{ type: "text", text: "legacy queue send" }],
      "queue",
      undefined,
      submission.requestId,
    );
    // The prompt fell through to send_message with queue mode.
    await waitFor(() => context.transport.commands.length === 1);
    const command = context.transport.commands[0]!;
    expect(command.command.case).toBe("sendMessage");
    if (command.command.case !== "sendMessage") throw new Error("expected sendMessage");
    expect(command.command.value.mode).toBe("queue");
    expect(command.clientMessageId).toBe(submission.requestId);
    context.transport.deliver(fx.commandResultFrame(command.commandId, "accepted"));
    await expect(pending).resolves.toEqual({ ok: true, value: { accepted: true } });
    expect(face.getSnapshot().promptError).toBeNull();
  });
});

describe("v2 queued submissions", () => {
  it("publishes a queue-mode send as a queued placeholder for the queue dock", async () => {
    const context = setup();
    await context.sessions.refresh();
    const reference = await openWith(context, [
      fx.turnStartEvent(1, 0, { turnId: "turn-1" }),
      fx.userMessageEvent(2, "long task", { turnId: "turn-1", clientMessageId: "cm-long" }),
      fx.toolCallEvent(3, "bash", "{}", { turnId: "turn-1", stepId: "step-1", callId: "call-1" }),
    ]);
    const face = faceOf(reference);
    await waitFor(() => face.getSnapshot().running === true);
    const submission = face.beginSubmission({ text: "queued while running", mode: "queue" });
    const prompt = face.prompt(
      [{ type: "text", text: "queued while running" }],
      "queue",
      undefined,
      submission.requestId,
    );
    await waitFor(() => context.transport.commands.length >= 1);
    const pending = face.getSnapshot().pendingSubmissions;
    // The stock transcript ignores `queued` placeholders; the composer QueueDock
    // renders them as the pending queue strip (DSH Web parity).
    expect(pending).toHaveLength(1);
    expect(pending[0]).toMatchObject({ requestId: submission.requestId, placement: "queued", text: "queued while running" });
    const command = context.transport.commands.at(-1)!;
    context.transport.deliver(fx.commandResultFrame(command.commandId, "succeeded"));
    await prompt;
  });
});

describe("v2 resumed runtime", () => {
  it("keeps the session running while a durable turn is open", async () => {
    const context = setup();
    await context.sessions.refresh();
    const reference = await openWith(context, [
      fx.turnStartEvent(1, 0, { turnId: "turn-1" }),
      fx.userMessageEvent(2, "long task", { turnId: "turn-1", clientMessageId: "cm-long" }),
      fx.toolCallEvent(3, "bash", "{}", { turnId: "turn-1", stepId: "step-1", callId: "call-1" }),
    ]);
    const face = faceOf(reference);
    await waitFor(() => face.getSnapshot().running === true);
    // A transient runtime frame restored after a suspend/reconnect can claim
    // idle while the durable Turn is still open; the running clock must stay
    // (the App used to lose the elapsed-time indicator on resume).
    context.transport.deliver(
      fx.runtimeFrame(SESSION_ID, "idle", { updatedAtUnixMs: BigInt(fx.TEST_TS_BASE + 30_000) }),
    );
    await new Promise((resolve) => setTimeout(resolve, 30));
    expect(face.getSnapshot().running).toBe(true);
  });
});

describe("v2 approvals", () => {
  it("forwards pending notices once and stops after resolution", async () => {
    const context = setup();
    await context.sessions.refresh();
    const events = [
      fx.turnStartEvent(1, 0, { turnId: "turn-1" }),
      fx.userMessageEvent(2, "please run it", { turnId: "turn-1", clientMessageId: "cm-notice" }),
      fx.noticeCreatedEvent(3, "notice-1", 1, {
        kind: "approval",
        title: "Run tests?",
        body: "approve to run",
        options: [{ optionId: "allow", label: "Allow", kind: "allow" }],
      }),
      fx.runtimeStateEvent(4, "waiting_approval"),
    ];
    const reference = await openWith(context, events);
    await waitFor(() => context.notices.length === 1);
    expect(context.notices[0]).toMatchObject({
      noticeId: "notice-1",
      sessionId: SESSION_ID,
      revision: 1,
      kind: "approval",
      title: "Run tests?",
      status: "open",
      options: [{ id: "allow", label: "Allow", kind: "allow" }],
    });
    // A second fold pass must not re-emit the same notice revision.
    context.transport.deliver(fx.runtimeFrame(SESSION_ID, "waiting_approval"));
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(context.notices).toHaveLength(1);

    context.transport.deliver(
      fx.eventsFrame(SESSION_ID, [fx.noticeResolvedEvent(5, "notice-1", 2, "allowed")]),
    );
    context.transport.deliver(
      fx.runtimeFrame(SESSION_ID, "idle", { updatedAtUnixMs: BigInt(fx.TEST_TS_BASE + 1_000) }),
    );
    // The open durable Turn keeps the session running even when a transient
    // runtime frame says idle; the Turn's own end settles it.
    context.transport.deliver(
      fx.eventsFrame(SESSION_ID, [fx.turnEndEvent(6, 1, "completed", { turnId: "turn-1" })]),
    );
    await waitFor(() => faceOf(reference).getSnapshot().running === false);
    expect(context.notices).toHaveLength(1);
  });

  it("notifies when a forwarded notice leaves the pending list", async () => {
    const context = setup();
    await context.sessions.refresh();
    await openWith(context, [
      fx.turnStartEvent(1, 0, { turnId: "turn-1" }),
      fx.userMessageEvent(2, "please run it", { turnId: "turn-1", clientMessageId: "cm-resolve" }),
      fx.noticeCreatedEvent(3, "notice-1", 1, { kind: "approval", title: "Run tests?" }),
    ]);
    await waitFor(() => context.notices.length === 1);
    expect(context.resolvedNotices).toHaveLength(0);

    context.transport.deliver(
      fx.eventsFrame(SESSION_ID, [fx.noticeResolvedEvent(4, "notice-1", 2, "allowed")]),
    );
    await waitFor(() => context.resolvedNotices.length === 1);
    expect(context.resolvedNotices[0]).toEqual({
      sessionId: SESSION_ID,
      noticeId: "notice-1",
      revision: 1,
    });
  });

  it("passes adapter responseJson through the respond_notice decision", async () => {
    const context = setup();
    await context.sessions.refresh();
    await openWith(context, [
      fx.turnStartEvent(1, 0, { turnId: "turn-1" }),
      fx.userMessageEvent(2, "clean up", { turnId: "turn-1", clientMessageId: "cm-answer" }),
      questionNoticeEvent(3, "notice-q", {
        source: "dsh",
        eventId: "evt-1",
        questions: [{ id: "scope", question: "清理哪些目录？", options: [{ label: "全部" }] }],
      }),
    ]);
    await waitFor(() => context.notices.length === 1);

    const responseJson = JSON.stringify({ scope: "全部" });
    const deciding = context.sessions.decideNotice("notice-q", "submit", 1, responseJson);
    await waitFor(() => context.transport.commands.length === 1);
    const command = context.transport.commands[0]!;
    expect(command.command.case).toBe("respondNotice");
    if (command.command.case !== "respondNotice") throw new Error("expected respondNotice");
    expect(command.command.value).toMatchObject({
      noticeId: "notice-q",
      optionId: "submit",
      noticeRevision: 1n,
      responseJson,
    });
    context.transport.deliver(fx.commandResultFrame(command.commandId, "accepted"));
    context.transport.deliver(fx.commandResultFrame(command.commandId, "succeeded"));
    await deciding;
  });

  it("keeps responseJson empty for a plain approval decision", async () => {
    const context = setup();
    await context.sessions.refresh();
    await openWith(context, [
      fx.turnStartEvent(1, 0, { turnId: "turn-1" }),
      fx.userMessageEvent(2, "please run it", { turnId: "turn-1", clientMessageId: "cm-approve" }),
      fx.noticeCreatedEvent(3, "notice-1", 1, {
        kind: "approval",
        options: [{ optionId: "allow", label: "Allow", kind: "allow" }],
      }),
    ]);
    await waitFor(() => context.notices.length === 1);

    const deciding = context.sessions.decideNotice("notice-1", "allow", 1);
    await waitFor(() => context.transport.commands.length === 1);
    const command = context.transport.commands[0]!;
    if (command.command.case !== "respondNotice") throw new Error("expected respondNotice");
    expect(command.command.value.responseJson).toBe("");
    context.transport.deliver(fx.commandResultFrame(command.commandId, "accepted"));
    context.transport.deliver(fx.commandResultFrame(command.commandId, "succeeded"));
    await deciding;
  });

  it("forwards question details and leaves the prompt to the question sheet", async () => {
    const context = setup();
    await context.sessions.refresh();
    const details = {
      source: "dsh",
      eventId: "evt-7",
      questions: [
        {
          id: "scope",
          header: "确认清理范围",
          question: "要清理哪些目录？",
          options: [{ label: "全部" }, { label: "仅缓存" }],
        },
      ],
    };
    const reference = await openWith(context, [
      fx.turnStartEvent(1, 0, { turnId: "turn-1" }),
      fx.userMessageEvent(2, "clean up", { turnId: "turn-1", clientMessageId: "cm-question" }),
      questionNoticeEvent(3, "notice-q", details, { turnId: "turn-1" }),
      fx.runtimeStateEvent(4, "waiting_input", { turnId: "turn-1" }),
    ]);
    const face = faceOf(reference);
    await waitFor(() => context.notices.length === 1);
    expect(context.notices[0]).toMatchObject({ noticeId: "notice-q", kind: "question", sessionId: SESSION_ID });
    expect(context.notices[0]?.details).toEqual(details);
    // The sheet answers this prompt, so the "open the DSH Web UI" reminder must
    // not take over the composer.
    await waitFor(() => face.getSnapshot().running === true);
    expect(face.getSnapshot().promptError).toBeNull();
  });

  it("keeps the reminder when a question notice has no answerable payload", async () => {
    const context = setup();
    await context.sessions.refresh();
    const reference = await openWith(context, [
      fx.turnStartEvent(1, 0, { turnId: "turn-1" }),
      fx.userMessageEvent(2, "clean up", { turnId: "turn-1", clientMessageId: "cm-broken-question" }),
      questionNoticeEvent(3, "notice-q", { source: "dsh", eventId: "evt-8" }, { turnId: "turn-1" }),
      fx.runtimeStateEvent(4, "waiting_input", { turnId: "turn-1" }),
    ]);
    await waitFor(() => faceOf(reference).getSnapshot().promptError?.error.code === "waiting_input");
  });
});

/* -------------------------------------------------------------------------- */
/* Selection                                                                  */
/* -------------------------------------------------------------------------- */

describe("v2 selection", () => {
  it("sends update_selection with the host catalog revision", async () => {
    const context = setup();
    await context.sessions.refresh();
    const reference = await openWith(context, closedTurnEvents());
    const session = faceOf(reference);

    const updating = session.setSelection({ model: "gpt-5.2" });
    await waitFor(() => context.transport.commands.length === 1);
    const command = context.transport.commands[0]!;
    expect(command.command.case).toBe("updateSelection");
    if (command.command.case !== "updateSelection") throw new Error("expected updateSelection");
    expect(command.command.value.catalogRevision).toBe("cat-42");
    expect(JSON.parse(command.command.value.selectionJson)).toEqual({
      model: "gpt-5.2",
      reasoningEffort: "medium",
      permissionMode: "default",
    });
    context.transport.deliver(fx.commandResultFrame(command.commandId, "accepted"));
    context.transport.deliver(fx.commandResultFrame(command.commandId, "succeeded"));
    await expect(updating).resolves.toEqual({ ok: true, value: { accepted: true } });
    expect(session.selectionSnapshot()).toMatchObject({ model: "gpt-5.2", available: true });
  });

  it("rolls the optimistic selection back when the command fails", async () => {
    const context = setup();
    await context.sessions.refresh();
    const reference = await openWith(context, closedTurnEvents());
    const session = faceOf(reference);

    const updating = session.setSelection({ model: "nope" });
    await waitFor(() => context.transport.commands.length === 1);
    const commandId = context.transport.commands[0]!.commandId;
    context.transport.deliver(
      fx.commandResultFrame(commandId, "failed", {
        errorCode: "unsupported_capability",
        errorMessage: "no such model",
      }),
    );
    const result = await updating;
    expect(result.ok).toBe(false);
    if (result.ok) throw new Error("expected failure");
    expect(result.error.code).toBe("unsupported_capability");
    expect(session.selectionSnapshot().model).toBe("gpt-5");
  });
});

/* -------------------------------------------------------------------------- */
/* Draft sessions                                                             */
/* -------------------------------------------------------------------------- */

describe("v2 drafts", () => {
  it("creates the real session with the first prompt as initial_text", async () => {
    const context = setup({ rows: [] });
    await context.sessions.refresh();
    // The composer picker selected a specific create target.
    context.client.createTarget = { hostId: "host-1", harnessId: "harness-dsh" };
    const draftId = await context.sessions.create({ cwd: "/work/new" });
    expect(draftId.startsWith("draft:")).toBe(true);
    expect(context.sessions.list.getSnapshot().ids).toContain(draftId);
    expect(context.sessions.list.getSnapshot().byId[draftId]?.blank).toBe(true);

    const reference = context.sessions.retain(draftId, { source: "test" });
    await reference.ready;
    const session = faceOf(reference);
    expect(session.getSnapshot().blank).toBe(true);

    const submission = session.beginSubmission({ text: "first message" });
    const prompt = session.prompt([{ type: "text", text: "first message" }], "queue", undefined, submission.requestId);
    await waitFor(() => context.transport.commands.length === 1);
    const command = context.transport.commands[0]!;
    expect(command.command.case).toBe("createSession");
    if (command.command.case !== "createSession") throw new Error("expected createSession");
    expect(command.command.value.initialText).toBe("first message");
    expect(command.command.value.cwd).toBe("/work/new");
    expect(command.hostId).toBe("host-1");
    expect(command.harnessId).toBe("harness-dsh");
    expect(command.clientMessageId).toBe(submission.requestId);

    // The Server reports the new id and the list gains the real row.
    context.client.rows = [
      row({ id: "sess-new", cwd: "/work/new", title: "first message", harness: "dsh" }),
    ];
    context.transport.deliver(fx.commandResultFrame(command.commandId, "accepted"));
    context.transport.deliver(
      fx.commandResultFrame(command.commandId, "succeeded", {
        resultJson: JSON.stringify({ sessionId: "sess-new" }),
      }),
    );
    await waitFor(() => context.transport.subscribers.some((entry) => entry.sessionId === "sess-new"));
    context.transport.deliver(
      fx.snapshotFrame("sess-new", [
        fx.turnStartEvent(1, 0, { turnId: "turn-1" }),
        fx.userMessageEvent(2, "first message", { turnId: "turn-1", clientMessageId: submission.requestId }),
      ]),
    );

    const result = await prompt;
    expect(result).toEqual({ ok: true, value: { accepted: true } });
    expect((session as unknown as { targetId: string | null }).targetId).toBe("sess-new");
    const list = context.sessions.list.getSnapshot();
    expect(list.byId[draftId]?.blank).toBe(false);
    expect(list.byId["sess-new"]).toBeUndefined();
    expect(reference.binding.eventSource.getSnapshot().entries.map((entry) => entry.event.type)).toEqual([
      "turn/start",
      "user/message",
    ]);
  });

  it("settles the first draft send when the create admits it, before the turn arms running", async () => {
    const context = setup({ rows: [] });
    await context.sessions.refresh();
    const draftId = await context.sessions.create({ cwd: "/work/new" });
    const reference = context.sessions.retain(draftId, { source: "test" });
    await reference.ready;
    const session = faceOf(reference);

    let acceptCalls = 0;
    let runningAtAccept: boolean | null = null;
    const submission = session.beginSubmission({
      text: "first message",
      onAccept: () => {
        acceptCalls += 1;
        runningAtAccept = session.getSnapshot().running;
      },
    });
    const prompt = session.prompt([{ type: "text", text: "first message" }], "queue", undefined, submission.requestId);
    await waitFor(() => context.transport.commands.length === 1);

    // The create is in flight and no Host turn exists yet: only the composer's
    // own sending state may be busy. Exposing running here made the stock
    // composer paint the Stop control beside the submit spinner.
    expect(session.getSnapshot().running).toBe(false);
    expect(session.getSnapshot().awaitingFirstTurn).toBe(true);

    const command = context.transport.commands[0]!;
    expect(command.command.case).toBe("createSession");
    context.client.rows = [row({ id: "sess-new", cwd: "/work/new", title: "first message", running: true })];
    context.transport.deliver(fx.commandResultFrame(command.commandId, "accepted"));
    context.transport.deliver(
      fx.commandResultFrame(command.commandId, "succeeded", {
        resultJson: JSON.stringify({ sessionId: "sess-new" }),
      }),
    );

    // Admission settles the composer before the window folds the new turn, so
    // running is still false when the acceptance callback runs.
    await waitFor(() => acceptCalls === 1);
    expect(runningAtAccept).toBe(false);

    await waitFor(() => context.transport.subscribers.some((entry) => entry.sessionId === "sess-new"));
    context.transport.deliver(
      fx.snapshotFrame("sess-new", [
        fx.turnStartEvent(1, 0, { turnId: "turn-1" }),
        fx.userMessageEvent(2, "first message", { turnId: "turn-1", clientMessageId: submission.requestId }),
      ]),
    );

    await expect(prompt).resolves.toEqual({ ok: true, value: { accepted: true } });
    expect(acceptCalls).toBe(1);
    await waitFor(() => session.getSnapshot().pendingSubmissions.length === 0);
    expect(session.getSnapshot().running).toBe(true);
  });

  it("reports the real target once a draft materialised, and null before", async () => {
    const context = setup({ rows: [] });
    await context.sessions.refresh();
    const draftId = await context.sessions.create({ cwd: "/work/new" });
    expect(context.sessions.sessionTargetId(draftId)).toBeNull();

    const reference = context.sessions.retain(draftId, { source: "test" });
    await reference.ready;
    const session = faceOf(reference);
    const submission = session.beginSubmission({ text: "first message" });
    const prompt = session.prompt([{ type: "text", text: "first message" }], "queue", undefined, submission.requestId);
    await waitFor(() => context.transport.commands.length === 1);
    const command = context.transport.commands[0]!;
    context.client.rows = [row({ id: "sess-new", cwd: "/work/new", title: "first message" })];
    context.transport.deliver(fx.commandResultFrame(command.commandId, "accepted"));
    context.transport.deliver(
      fx.commandResultFrame(command.commandId, "succeeded", {
        resultJson: JSON.stringify({ sessionId: "sess-new" }),
      }),
    );
    await waitFor(() => context.transport.subscribers.some((entry) => entry.sessionId === "sess-new"));
    context.transport.deliver(
      fx.snapshotFrame("sess-new", [fx.turnStartEvent(1, 0, { turnId: "turn-1" })]),
    );
    await expect(prompt).resolves.toEqual({ ok: true, value: { accepted: true } });
    // The route keeps the draft id; the composer uses this to stop showing the
    // new-session Harness control once the Host session exists.
    expect(context.sessions.sessionTargetId(draftId)).toBe("sess-new");
    expect(context.sessions.sessionTargetId("sess-new")).toBe("sess-new");
  });
});

describe("v2 input prompts", () => {
  it("raises and clears a visible reminder while the Host waits for a user answer", async () => {
    const context = setup();
    await context.sessions.refresh();
    const reference = await openWith(context, closedTurnEvents());
    const face = faceOf(reference);

    context.transport.deliver(fx.eventsFrame(SESSION_ID, [
      fx.runtimeStateEvent(7, "waiting_input", { turnId: "turn-0", reason: "question" }),
    ]));
    await waitFor(() => face.getSnapshot().promptError?.error.code === "waiting_input");
    expect(face.getSnapshot().promptError?.error.message).toContain("等待你的确认");
    // The paused turn is still active: the composer must keep offering Stop.
    expect(face.getSnapshot().running).toBe(true);

    context.transport.deliver(fx.eventsFrame(SESSION_ID, [
      fx.runtimeStateEvent(8, "idle", { turnId: "turn-0" }),
    ]));
    await waitFor(() => face.getSnapshot().promptError === null);
    expect(face.getSnapshot().running).toBe(false);
  });
});

describe("v2 prompt admission", () => {
  it("does not expose a running turn until the Host admits the prompt", async () => {
    const context = setup();
    await context.sessions.refresh();
    const reference = await openWith(context, closedTurnEvents());
    const session = faceOf(reference);
    const submission = session.beginSubmission({ text: "second message" });
    const prompt = session.prompt(
      [{ type: "text", text: "second message" }],
      "queue",
      undefined,
      submission.requestId,
    );
    await waitFor(() => context.transport.commands.length === 1);
    // While the Host is admitting the prompt the composer is in its own sending
    // state; `running` must stay false or the stock composer also paints Stop.
    expect(session.getSnapshot().running).toBe(false);
    const command = context.transport.commands[0]!;
    context.transport.deliver(fx.commandResultFrame(command.commandId, "running"));
    context.transport.deliver(fx.commandResultFrame(command.commandId, "succeeded"));
    await expect(prompt).resolves.toEqual({ ok: true, value: { accepted: true } });
    // The turn's own event stream arms the running state.
    context.transport.deliver(
      fx.snapshotFrame(SESSION_ID, [
        fx.turnStartEvent(7, 1, { turnId: "turn-1" }),
        fx.userMessageEvent(8, "second message", { turnId: "turn-1", clientMessageId: submission.requestId }),
      ]),
    );
    await waitFor(() => session.getSnapshot().running === true);
  });
});

describe("v2 session switching", () => {
  it("keeps a running session's controller open after it is unretained", async () => {
    const context = setup();
    await context.sessions.refresh();
    const reference = await openWith(context, closedTurnEvents());
    const session = faceOf(reference);
    const submission = session.beginSubmission({ text: "run in background" });
    const prompt = session.prompt([{ type: "text", text: "run in background" }], "queue", undefined, submission.requestId);
    await waitFor(() => context.transport.commands.length === 1);
    // The user switches away while the send is still being observed.
    reference.release();
    await new Promise((resolve) => setTimeout(resolve, 30));
    // Still observed: an immediate release used to unsubscribe here and reject
    // the in-flight command with "session was reset".
    expect(context.transport.unsubscribes.includes(SESSION_ID)).toBe(false);
    expect(context.transport.subscribers.some((entry) => entry.sessionId === SESSION_ID)).toBe(true);
    const command = context.transport.commands[0]!;
    context.transport.deliver(fx.commandResultFrame(command.commandId, "running"));
    context.transport.deliver(fx.commandResultFrame(command.commandId, "succeeded"));
    context.transport.deliver(
      fx.snapshotFrame(SESSION_ID, [fx.turnStartEvent(7, 1, { turnId: "turn-1" })]),
    );
    await prompt;
    // Once the turn is over and nothing is retained, the deferred release runs.
    // The durable user message retires the optimistic echo, and the closed turn
    // lets the deferred release run.
    context.transport.deliver(
      fx.snapshotFrame(SESSION_ID, [
        fx.turnStartEvent(7, 1, { turnId: "turn-1" }),
        fx.userMessageEvent(8, "run in background", {
          turnId: "turn-1",
          clientMessageId: submission.requestId,
        }),
        fx.turnEndEvent(9, 1, "completed", { turnId: "turn-1" }),
      ]),
    );
    await waitFor(() => context.transport.unsubscribes.includes(SESSION_ID));
    expect(session.getSnapshot().promptError).toBeNull();
  });
});

describe("v2 state events", () => {
  it("applies selection session_meta events without waiting for a REST poll", async () => {
    const context = setup();
    await context.sessions.refresh();
    const reference = await openWith(context, closedTurnEvents());

    context.transport.deliver(fx.eventsFrame(SESSION_ID, [
      fx.sessionMetaEvent(7, { model: "model-live", reasoningEffort: "high", permissionMode: "plan" }),
    ]));
    await waitFor(() => faceOf(reference).selectionSnapshot().model === "model-live");

    const face = faceOf(reference);
    expect(face.getSnapshot()).toMatchObject({
      model: "model-live",
      reasoningEffort: "high",
      permissionMode: "plan",
    });

    // A later REST row with the old values (same signature) must not roll the
    // event-applied selection back.
    await context.sessions.refresh();
    expect(face.getSnapshot().model).toBe("model-live");
  });

  it("renders durable queue_state events in the stock inbox projection", async () => {
    const context = setup();
    await context.sessions.refresh();
    const reference = await openWith(context, closedTurnEvents());

    context.transport.deliver(fx.eventsFrame(SESSION_ID, [fx.queueStateEvent(7, 1, { itemIds: ["q1"] })]));
    const inboxOf = faceOf(reference).projections.faceOf("inbox");
    await waitFor(() => ((inboxOf.getSnapshot() as { "next-turn"?: unknown[] })["next-turn"]?.length ?? 0) === 1);
    const items = (inboxOf.getSnapshot() as { "next-turn": Array<{ id: string; state: string }> })["next-turn"];
    expect(items[0]).toMatchObject({ id: "q1", state: "queued" });
  });

  it("shortens a failed queue row's reason so the phone strip keeps its actions", async () => {
    // The stock QueueDock renders `lastError.message` in a nowrap, non-shrinking
    // status cell; a long needs_attention sentence pushed the retry/remove buttons
    // out of a 390px panel (overflow is clipped => untappable). AW must hand the
    // stock dock a short reason while keeping the machine-readable code.
    const context = setup();
    await context.sessions.refresh();
    const reference = await openWith(context, closedTurnEvents());

    const event = fx.queueStateEvent(7, 2, { itemIds: ["q1"] });
    const body = event.body as { event: { value: { items: Array<{ state: string; lastErrorJson: string }> } } };
    body.event.value.items[0]!.state = "failed";
    body.event.value.items[0]!.lastErrorJson = JSON.stringify({
      code: "needs_attention",
      message: "the connector restarted or the command result is unknown; the prompt was not re-sent",
    });
    context.transport.deliver(fx.eventsFrame(SESSION_ID, [event]));

    const inboxOf = faceOf(reference).projections.faceOf("inbox");
    await waitFor(() => ((inboxOf.getSnapshot() as { "next-turn"?: unknown[] })["next-turn"]?.length ?? 0) === 1);
    const items = (inboxOf.getSnapshot() as {
      "next-turn": Array<{ id: string; state: string; lastError?: { code?: string; message?: string } }>;
    })["next-turn"];
    expect(items[0]).toMatchObject({ id: "q1", state: "failed" });
    expect(items[0]!.lastError?.code).toBe("needs_attention");
    const message = items[0]!.lastError?.message ?? "";
    expect(message).not.toContain("the prompt was not re-sent");
    expect(message.length).toBeLessThanOrEqual(30);
  });
});
