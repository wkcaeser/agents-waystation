import { describe, expect, it, vi } from "vitest";
import { EventGap, EventValidationError } from "./errors";
import { DEFAULT_MAX_EARLIER_EVENTS, EventLogStore, validateConversationEvent } from "./eventLog";
import { foldSession } from "./fold";
import * as fx from "./testFixtures";

function linearLog(count: number, startSeq = 1): fx.ConversationEvent[] {
  const events: fx.ConversationEvent[] = [];
  let turn = -1;
  for (let index = 0; index < count; index += 1) {
    const seq = startSeq + index;
    const position = index % 5;
    if (position === 0) {
      turn += 1;
      events.push(fx.turnStartEvent(seq, turn, { turnId: `t${turn}` }));
    } else if (position === 1) {
      events.push(fx.userMessageEvent(seq, `hello ${turn}`, { turnId: `t${turn}`, rpcId: `rpc-${turn}-${index}` }));
    } else if (position === 2) {
      events.push(fx.assistantDeltaEvent(seq, `chunk ${index}`, { turnId: `t${turn}`, messageId: `m${turn}` }));
    } else if (position === 3) {
      events.push(fx.assistantMessageEvent(seq, `answer ${turn}`, { turnId: `t${turn}`, messageId: `m${turn}` }));
    } else {
      events.push(fx.turnEndEvent(seq, turn, "completed", { turnId: `t${turn}` }));
    }
  }
  return events;
}

describe("EventLogStore", () => {
  it("applies a contiguous snapshot and exposes window metadata", () => {
    const events = linearLog(6);
    const store = new EventLogStore({ sessionId: "s1" });
    store.applySnapshot(1n, 6n, events, false);

    expect(store.lastSeq).toBe(6n);
    expect(store.earliestSeq).toBe(1n);
    expect(store.size).toBe(6);
    expect(store.hasOlder).toBe(false);
    expect(store.sessionId).toBe("s1");
    expect(store.getWindow()).toEqual(events);
  });

  it("is idempotent for replayed batches (event_id/seq dedupe)", () => {
    const events = linearLog(7);
    const store = new EventLogStore();
    const first = store.appendEvents(events);
    expect(first.applied).toBe(7);
    const viewOnce = store.getWindow();
    const foldOnce = foldSession(viewOnce);

    const second = store.appendEvents(events);
    expect(second.applied).toBe(0);
    expect(second.duplicate).toBe(7);
    expect(second.gap).toBeNull();
    expect(store.getWindow()).toEqual(viewOnce);
    expect(foldSession(store.getWindow())).toEqual(foldOnce);

    // Replaying the same events one more time in a different chunking changes
    // nothing either.
    store.appendEvents(events.slice(0, 3));
    store.appendEvents(events.slice(3));
    expect(store.getWindow()).toEqual(viewOnce);
  });

  it("detects a seq hole, keeps the prefix and invokes the resync callback", () => {
    const events = linearLog(4);
    const onGap = vi.fn();
    const store = new EventLogStore({ onGap });
    store.appendEvents(events.slice(0, 2));

    const result = store.appendEvents([events[3]!]);

    expect(result.applied).toBe(0);
    expect(result.gap).not.toBeNull();
    expect(result.gap!.expectedSeq).toBe(3n);
    expect(result.gap!.receivedSeq).toBe(4n);
    expect(onGap).toHaveBeenCalledTimes(1);
    expect(store.getWindow()).toEqual(events.slice(0, 2));
    expect(store.lastSeq).toBe(2n);
  });

  it("keeps a contiguous prefix before a mid-batch hole", () => {
    const events = linearLog(5);
    const store = new EventLogStore();
    const result = store.appendEvents([events[0]!, events[1]!, events[4]!]);

    expect(result.applied).toBe(2);
    expect(result.gap!.expectedSeq).toBe(3n);
    expect(store.getWindow()).toHaveLength(2);
  });

  it("refuses a different event_id reusing an existing seq", () => {
    const events = linearLog(3);
    const store = new EventLogStore();
    store.appendEvents(events);
    const impostor = { ...events[2]!, eventId: "different-event", tsUnixMs: 1n };

    expect(() => store.appendEvents([impostor])).toThrow(EventValidationError);
  });

  it("validates required invariants before entering the log", () => {
    const store = new EventLogStore();
    expect(() => store.appendEvents([fx.turnStartEvent(1, 0, { ts: 0 })])).toThrow(EventValidationError);
    expect(() => store.appendEvents([fx.turnStartEvent(1, 0, { eventId: "" })])).toThrow(EventValidationError);
    expect(() => store.appendEvents([fx.userMessageEvent(1, "no rpc")])).toThrow(EventValidationError);
    expect(() => store.appendEvents([fx.assistantDeltaEvent(1, "x")])).toThrow(EventValidationError);
    expect(() => store.appendEvents([fx.toolCallEvent(1, "", "name")])).toThrow(EventValidationError);
  });

  it("accepts a valid event without throwing and rejects unknown body/type mismatches", () => {
    const event = fx.turnStartEvent(1, 0);
    expect(() => validateConversationEvent(event)).not.toThrow();
    const mismatched = fx.assistantDeltaEvent(1, "x", { messageId: "m1" });
    const broken = { ...mismatched, type: "turn/start" };
    expect(() => validateConversationEvent(broken)).toThrow(EventValidationError);
  });

  it("prepends older pages and honors the explicit has_more terminator", () => {
    const events = linearLog(8);
    const store = new EventLogStore();
    store.applySnapshot(5n, 8n, events.slice(4), true);
    expect(store.hasOlder).toBe(true);

    const first = store.prependEvents(events.slice(2, 4), true);
    expect(first.applied).toBe(2);
    expect(store.earliestSeq).toBe(3n);
    expect(store.hasOlder).toBe(true);

    const second = store.prependEvents(events.slice(0, 2), false);
    expect(second.applied).toBe(2);
    expect(store.earliestSeq).toBe(1n);
    expect(store.size).toBe(8);
    expect(store.hasOlder).toBe(false);
    expect(store.getWindow()).toEqual(events);
  });

  it("treats re-fetched events as duplicates instead of corrupting the window", () => {
    const events = linearLog(6);
    const store = new EventLogStore();
    store.applySnapshot(3n, 6n, events.slice(2), true);

    const result = store.prependEvents(events.slice(2), true);
    expect(result.applied).toBe(0);
    expect(result.duplicate).toBe(4);
    expect(store.earliestSeq).toBe(3n);
  });

  it("throws EventGap when a fetched page does not connect to the window", () => {
    const events = linearLog(8);
    const store = new EventLogStore();
    store.applySnapshot(5n, 8n, events.slice(4), true);

    expect(() => store.prependEvents(events.slice(0, 2), true)).toThrow(EventGap);
  });

  it("bounds memory and flips hasOlder when trimming the tail window", () => {
    const events = linearLog(25);
    const store = new EventLogStore({ limits: { maxEvents: 10, maxEarlierEvents: 4 } });
    store.appendEvents(events);

    expect(store.size).toBeLessThanOrEqual(10);
    expect(store.lastSeq).toBe(25n);
    expect(store.earliestSeq).toBeGreaterThan(1n);
    expect(store.hasOlder).toBe(true);
    // Window stays contiguous after trimming.
    const window = store.getWindow();
    for (let i = 1; i < window.length; i += 1) {
      expect(window[i]!.seq).toBe(window[i - 1]!.seq + 1n);
    }
  });

  it("bounds earlier pages loaded through prepend", () => {
    const events = linearLog(20, 100);
    const store = new EventLogStore({ limits: { maxEvents: 10, maxEarlierEvents: 4 } });
    store.applySnapshot(100n, 119n, events, false);
    expect(store.size).toBeLessThanOrEqual(10);
    expect(store.hasOlder).toBe(true);

    const earliest = store.earliestSeq;
    // A page that connects to the current earliest but exceeds the earlier cap.
    const page = linearLog(6, Number(earliest) - 6);
    const result = store.prependEvents(page, true);

    // The recent window and the earlier region have separate budgets, so total
    // memory is bounded by maxEvents + maxEarlierEvents (10 + 4).
    expect(store.size).toBeLessThanOrEqual(14);
    // The cap is reported explicitly and hasOlder is cleared: the UI must stop
    // offering a "Load earlier" button whose clicks cannot add anything.
    expect(result.limitReached).toBe(true);
    expect(store.hasOlder).toBe(false);
  });

  it("keeps a prepended page when the recent window is already at maxEvents", () => {
    // A live session's first open appends the backfilled native history, which
    // fills the recent window. "Load earlier" then fetches older pages; the old
    // whole-log cap dropped every fetched page in the same call, so the click did
    // nothing. The page must be retained and the window must grow.
    const events = linearLog(25);
    const store = new EventLogStore({ limits: { maxEvents: 10, maxEarlierEvents: 12 } });
    store.appendEvents(events);
    expect(store.size).toBe(10);
    expect(store.hasOlder).toBe(true);

    const earliest = store.earliestSeq;
    const page = linearLog(6, Number(earliest) - 6);
    const result = store.prependEvents(page, true);

    expect(result.applied).toBe(6);
    expect(store.size).toBe(16);
    expect(store.earliestSeq).toBe(page[0]!.seq);
    expect(store.hasOlder).toBe(true);
    // The retained window stays contiguous.
    const window = store.getWindow();
    for (let index = 1; index < window.length; index += 1) {
      expect(window[index]!.seq).toBe(window[index - 1]!.seq + 1n);
    }
  });

  it("grows over repeated Load earlier pages until the earlier budget is reached", () => {
    const store = new EventLogStore({ limits: { maxEvents: 10, maxEarlierEvents: 12 } });
    store.appendEvents(linearLog(25));
    expect(store.size).toBe(10);

    let earliest = store.earliestSeq;
    const sizes: number[] = [];
    const limitReached: boolean[] = [];
    for (let page = 0; page < 3; page += 1) {
      const fetched = linearLog(5, Number(earliest) - 5);
      const result = store.prependEvents(fetched, true);
      sizes.push(store.size);
      limitReached.push(result.limitReached);
      earliest = store.earliestSeq;
    }

    // Each click grows the window until the earlier region (its own budget of
    // 12) hits its cap; the earlier pages are not evicted by the recent budget.
    expect(sizes).toEqual([15, 20, 22]);
    expect(limitReached).toEqual([false, false, true]);
    // The third click hit the cap, so the UI stops offering Load earlier.
    expect(store.hasOlder).toBe(false);
  });

  it("reaches the native start for an 11k-event session within the default earlier budget", () => {
    // The production long live session has ~11.3k events of streaming deltas;
    // its earlier region must hold all of them so Load earlier can walk back to
    // the native start instead of dead-ending at the 2000-event cap.
    const events = linearLog(11_274);
    const store = new EventLogStore();
    store.appendEvents(events);
    expect(store.size).toBeLessThanOrEqual(2000);
    expect(store.hasOlder).toBe(true);

    let pages = 0;
    while (store.hasOlder && pages < 100) {
      const earliest = Number(store.earliestSeq);
      const from = Math.max(1, earliest - 500);
      const page = events.slice(from - 1, earliest - 1);
      const result = store.prependEvents(page, from > 1);
      expect(result.limitReached).toBe(false);
      pages += 1;
      if (result.applied === 0) break;
    }

    expect(pages).toBeGreaterThan(15);
    expect(store.earliestSeq).toBe(1n);
    expect(store.size).toBe(events.length);
    expect(store.hasOlder).toBe(false);
  });

  it("retains earlier history within the default budget and reports window stats", () => {
    // 40 000 older events loaded in pages stay below the 50 000-event default
    // budget, so every page is retained (no cap eviction, limitReached never
    // true), and the debug stats expose the retained size/bytes.
    const total = 40_000;
    const events = linearLog(total);
    const store = new EventLogStore();
    store.applySnapshot(BigInt(total - 9), BigInt(total), events.slice(total - 10), true);
    let pages = 0;
    while (store.hasOlder && pages < 200) {
      const earliest = Number(store.earliestSeq);
      const from = Math.max(1, earliest - 500);
      const page = events.slice(from - 1, earliest - 1);
      expect(store.prependEvents(page, from > 1).limitReached).toBe(false);
      pages += 1;
    }
    expect(store.earliestSeq).toBe(1n);
    expect(store.size).toBe(total);
    const stats = store.windowStats;
    expect(stats.events).toBe(total);
    expect(stats.earlierEvents).toBe(total - 10);
    expect(stats.approxBytes).toBeGreaterThan(total);
  });

  it("honors an explicit finite earlier cap and accepts an explicit Infinity", () => {
    const events = linearLog(100);
    const capped = new EventLogStore({ limits: { maxEvents: 10, maxEarlierEvents: 5 } });
    capped.applySnapshot(91n, 100n, events.slice(90), true);
    expect(capped.prependEvents(events.slice(85, 90), true).limitReached).toBe(false);
    expect(capped.size).toBe(15);
    expect(capped.prependEvents(events.slice(80, 85), true).limitReached).toBe(true);
    expect(capped.hasOlder).toBe(false);

    const unlimited = new EventLogStore({ limits: { maxEvents: 10, maxEarlierEvents: Number.POSITIVE_INFINITY } });
    unlimited.applySnapshot(91n, 100n, events.slice(90), true);
    for (const start of [85, 80, 75]) {
      expect(unlimited.prependEvents(events.slice(start, start + 5), true).limitReached).toBe(false);
    }
    expect(unlimited.size).toBe(25);
    expect(unlimited.hasOlder).toBe(true);
  });

  it("bounds the earlier region by default so extremely long sessions cannot grow without limit", () => {
    const total = DEFAULT_MAX_EARLIER_EVENTS + 250;
    const store = new EventLogStore();
    store.applySnapshot(BigInt(total - 9), BigInt(total), linearLog(10, total - 9), true);
    let pages = 0;
    let limitReached = false;
    while (store.hasOlder && pages < 300) {
      const earliest = Number(store.earliestSeq);
      const from = Math.max(1, earliest - 500);
      const page = linearLog(earliest - from, from);
      const result = store.prependEvents(page, from > 1);
      limitReached = limitReached || result.limitReached;
      pages += 1;
      if (page.length === 0) break;
    }
    expect(limitReached).toBe(true);
    // The cap also clears hasOlder so the UI stops offering a no-op button.
    expect(store.hasOlder).toBe(false);
    expect(store.size).toBeLessThanOrEqual(DEFAULT_MAX_EARLIER_EVENTS + 10);
  });

  it("applySnapshot replaces the window and is idempotent", () => {
    const first = linearLog(5);
    const second = linearLog(4);
    const store = new EventLogStore();
    store.applySnapshot(1n, 5n, first, false);
    store.applySnapshot(1n, 4n, second, false);

    expect(store.getWindow()).toEqual(second);
    expect(store.lastSeq).toBe(4n);

    store.applySnapshot(1n, 4n, second, false);
    expect(store.getWindow()).toEqual(second);
  });

  it("bumps revision for an empty snapshot and clears the prepend limit flag", () => {
    const store = new EventLogStore();
    store.applySnapshot(1n, 4n, linearLog(4), true);
    const before = store.revision;
    store.applySnapshot(0n, 0n, [], false);
    expect(store.revision).toBeGreaterThan(before);
    expect(store.size).toBe(0);
    expect(store.hasOlder).toBe(false);
    expect(store.prependLimitReached).toBe(false);
  });

  it("rejects snapshots whose range does not match the events", () => {
    const events = linearLog(3);
    const store = new EventLogStore();
    expect(() => store.applySnapshot(1n, 5n, events, false)).toThrow(EventValidationError);
    expect(() => store.applySnapshot(2n, 3n, events, false)).toThrow(EventValidationError);
    expect(() => store.applySnapshot(1n, 3n, [events[0]!, events[2]!], false)).toThrow(EventValidationError);
  });
});
