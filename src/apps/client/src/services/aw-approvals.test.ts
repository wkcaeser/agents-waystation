import { afterAll, beforeAll, describe, expect, it, vi } from "vitest";
import { getAwLocale, setAwLocale } from "../i18n";
import {
  approvalStateMessage,
  approvalCardState,
  approvalCapabilityEnabled,
  classifyNoticeError,
  decideNotice,
  dispatchApprovalRequests,
  mergeAwNotice,
  noticeDecisionRoles,
  noticeEffectiveStatus,
  noticeKindLabel,
  noticeIsActionable,
  parseAwNotice,
  parseAwNoticeItem,
  parseNoticeQuestionFields,
  toApprovalRequest,
  upsertAwNotice,
  type AwNotice,
} from "./aw-approvals";

const NOW = 1_700_000_000_000;

let previousLocale: "zh" | "en";
beforeAll(() => {
  previousLocale = getAwLocale();
  setAwLocale("zh");
});
afterAll(() => {
  setAwLocale(previousLocale);
});

function notice(overrides: Partial<AwNotice> = {}): AwNotice {
  return {
    noticeId: "n-1",
    revision: 3,
    status: "open",
    statusRaw: "open",
    kind: "command_approval",
    title: "Run rm -rf build",
    body: "The agent wants to run a destructive command.",
    options: [
      { id: "accept", label: "Allow once", style: "primary" },
      { id: "acceptForSession", label: "Allow for session", style: "secondary" },
      { id: "decline", label: "Deny", style: "danger" },
    ],
    details: { command: "rm -rf build", callId: "call-7" },
    createdAt: "2026-11-12T00:00:00Z",
    expiresAt: "",
    resolvedOptionId: "",
    resolvedAt: "",
    resolvedByDeviceId: "",
    ...overrides,
  };
}

describe("aw-approvals: payload parsing", () => {
  it("parses a notice payload without throwing on unknown fields", () => {
    const parsed = parseAwNotice(
      JSON.stringify({
        noticeId: "n-9",
        revision: 2,
        status: "open",
        kind: "permissions",
        title: "Allow write?",
        options: [{ id: "accept", label: "Allow" }, { id: "deny", label: "Deny" }, { id: "accept", label: "dup" }],
        extra: { nested: true },
      }),
      1,
    );
    expect(parsed.ok).toBe(true);
    if (!parsed.ok) return;
    expect(parsed.notice.noticeId).toBe("n-9");
    expect(parsed.notice.revision).toBe(2);
    expect(parsed.notice.options).toHaveLength(2);
  });

  it("accepts a nested `notice` snapshot from a timeline row", () => {
    const parsed = parseAwNotice({ sessionId: "s-1", notice: { noticeId: "n-2", status: "resolved", resolvedOptionId: "deny", options: [{ id: "deny", label: "Deny" }] } }, 5);
    expect(parsed.ok).toBe(true);
    if (!parsed.ok) return;
    expect(parsed.notice.noticeId).toBe("n-2");
    expect(parsed.notice.status).toBe("resolved");
    expect(parsed.notice.revision).toBe(5);
  });

  it("reports a readable reason for malformed payloads", () => {
    expect(parseAwNotice("{bad", 1)).toMatchObject({ ok: false, reason: expect.stringContaining("JSON") });
    expect(parseAwNotice({ title: "no id" }, 1)).toMatchObject({ ok: false, reason: expect.stringContaining("noticeId") });
  });

  it("carries the timeline session id through item parsing", () => {
    const parsed = parseAwNoticeItem({ payloadJson: JSON.stringify({ noticeId: "n-3", options: [] }), revision: 4n, sessionId: "s-9" });
    expect(parsed.ok).toBe(true);
    if (!parsed.ok) return;
    expect(parsed.notice.sessionId).toBe("s-9");
    expect(parsed.notice.revision).toBe(4);
  });

  it("parses question fields from JSON-schema style details", () => {
    const fields = parseNoticeQuestionFields({
      fields: {
        type: "object",
        required: ["q1"],
        properties: {
          q1: { type: "string", title: "Name?", enum: ["A", "B"] },
          q2: { type: "string", format: "textarea", description: "Notes" },
        },
      },
    });
    expect(fields.map((field) => field.name)).toEqual(["q1", "q2"]);
    expect(fields[0]!.type).toBe("select");
    expect(fields[0]!.required).toBe(true);
    expect(fields[1]!.type).toBe("textarea");
  });
});

describe("aw-approvals: card state", () => {
  it("marks an expired open notice as expired", () => {
    const expired = notice({ expiresAt: new Date(NOW - 1000).toISOString() });
    expect(noticeEffectiveStatus(expired, NOW)).toBe("expired");
    expect(approvalCardState(expired, { capabilities: { approve: true }, now: NOW })).toBe("expired");
    expect(noticeIsActionable(expired, { approve: true }, false, NOW)).toBe(false);
  });

  it("greys out the card when the harness cannot approve", () => {
    expect(approvalCapabilityEnabled({ approve: false })).toBe(false);
    expect(approvalCapabilityEnabled({ approve: true })).toBe(true);
    expect(approvalCapabilityEnabled(null)).toBe(false);
    expect(approvalCardState(notice(), { capabilities: { approve: false }, now: NOW })).toBe("readonly");
    expect(noticeIsActionable(notice(), { approve: false }, false, NOW)).toBe(false);
  });

  it("keeps a resolved card terminal even when a stale open copy arrives", () => {
    const resolved = notice({ status: "resolved", resolvedOptionId: "accept", resolvedAt: "2026-11-12T00:01:00Z" });
    const merged = mergeAwNotice(resolved, notice({ status: "open", revision: 3 }));
    expect(merged.status).toBe("resolved");
    expect(approvalCardState(merged, { capabilities: { approve: true }, now: NOW })).toBe("resolved");
  });

  it("accepts a newer revision over a terminal local copy (cross-device convergence)", () => {
    const local = notice({ status: "resolved", revision: 3, resolvedOptionId: "decline" });
    const incoming = notice({ status: "open", revision: 4 });
    expect(mergeAwNotice(local, incoming).revision).toBe(4);
    expect(upsertAwNotice([local], incoming)[0]!.revision).toBe(4);
  });

  it("splits allow/deny/session options for the stock approval card", () => {
    const roles = noticeDecisionRoles(notice());
    expect(roles.allow).toBe("accept");
    expect(roles.deny).toBe("decline");
    expect(roles.always).toBe("acceptForSession");
    expect(roles.others).toEqual([]);
  });
});

describe("aw-approvals: decision flow", () => {
  it("submits once with the card revision", async () => {
    const decide = vi.fn(async () => undefined);
    const refresh = vi.fn(async () => null);
    const outcome = await decideNotice({ notice: notice(), optionId: "accept", decide, refresh, now: NOW });
    expect(outcome.kind).toBe("decided");
    expect(decide).toHaveBeenCalledWith("n-1", "accept", 3, undefined);
    expect(refresh).not.toHaveBeenCalled();
  });

  it("refreshes on a revision conflict and retries exactly once", async () => {
    const decide = vi
      .fn<(noticeId: string, optionId: string, revision: number, responseJson?: string) => Promise<void>>()
      .mockRejectedValueOnce({ code: "notice_not_open", status: 409 })
      .mockResolvedValueOnce(undefined);
    const refresh = vi.fn(async () => notice({ revision: 5 }));
    const onRetry = vi.fn();
    const outcome = await decideNotice({ notice: notice(), optionId: "accept", decide, refresh, onRetry, now: NOW });
    expect(outcome.kind).toBe("decided");
    expect(refresh).toHaveBeenCalledWith("n-1");
    expect(decide).toHaveBeenCalledTimes(2);
    expect(decide).toHaveBeenLastCalledWith("n-1", "accept", 5, undefined);
    expect(onRetry).toHaveBeenCalledWith({ fromRevision: 3, toRevision: 5 });
  });

  it("returns a conflict when the refreshed revision is still the same", async () => {
    const decide = vi.fn(async () => {
      throw { code: "revision_conflict" };
    });
    const refresh = vi.fn(async () => notice({ revision: 3 }));
    const outcome = await decideNotice({ notice: notice(), optionId: "accept", decide, refresh, now: NOW });
    expect(outcome.kind).toBe("conflict");
    expect(decide).toHaveBeenCalledTimes(1);
  });

  it("stops after a second conflict instead of looping", async () => {
    const decide = vi.fn(async () => {
      throw { status: 409 };
    });
    const refresh = vi.fn(async () => notice({ revision: 6 }));
    const outcome = await decideNotice({ notice: notice(), optionId: "accept", decide, refresh, now: NOW });
    expect(outcome.kind).toBe("conflict");
    expect(decide).toHaveBeenCalledTimes(2);
  });

  it("converges to the other device's decision when the refresh is terminal", async () => {
    const decide = vi.fn(async () => {
      throw { code: "notice_not_open" };
    });
    const refresh = vi.fn(async () => notice({ revision: 4, status: "resolved", resolvedOptionId: "decline" }));
    const outcome = await decideNotice({ notice: notice(), optionId: "accept", decide, refresh, now: NOW });
    expect(outcome.kind).toBe("not-actionable");
    if (outcome.kind !== "not-actionable") return;
    expect(outcome.notice.status).toBe("resolved");
    expect(outcome.message).toContain("其他设备");
  });

  it("refuses to submit for an expired notice", async () => {
    const decide = vi.fn(async () => undefined);
    const expired = notice({ expiresAt: new Date(NOW - 1).toISOString() });
    const outcome = await decideNotice({ notice: expired, optionId: "accept", decide, refresh: async () => null, now: NOW });
    expect(outcome.kind).toBe("not-actionable");
    expect(decide).not.toHaveBeenCalled();
  });

  it("maps transport failures to readable errors", async () => {
    const decide = vi.fn(async () => {
      throw { code: "host_offline" };
    });
    const outcome = await decideNotice({ notice: notice(), optionId: "accept", decide, refresh: async () => null, now: NOW });
    expect(outcome.kind).toBe("error");
    if (outcome.kind !== "error") return;
    expect(outcome.error.code).toBe("host_offline");
    expect(outcome.error.retryable).toBe(true);
  });

  it("classifies the observed WTP notice failure codes", () => {
    expect(classifyNoticeError({ code: "notice_not_found" }).code).toBe("not_found");
    expect(classifyNoticeError({ code: "invalid_option" }).code).toBe("invalid_option");
    expect(classifyNoticeError({ code: "unsupported_capability" }).readonly).toBe(true);
    expect(classifyNoticeError({ code: "result_unknown" }).requiresRefresh).toBe(true);
    expect(classifyNoticeError({ code: "command_expired" }).code).toBe("expired");
    expect(classifyNoticeError({ status: 409 }).code).toBe("revision_conflict");
    expect(classifyNoticeError(new Error("boom")).message).toBe("boom");
  });
});

describe("aw-approvals: DSH bridge", () => {
  it("builds an approval/request payload with a revision-scoped key", () => {
    const answer = vi.fn(async () => ({ kind: "decided" as const, notice: notice(), attempts: 1 }));
    const request = toApprovalRequest(notice(), answer, "s-42");
    expect(request.kind).toBe("approval/request");
    expect(request.sessionId).toBe("s-42");
    expect(request.requestKey).toBe("n-1:3");
    expect(request.callId).toBe("call-7");
    expect(request.toolName).toBe("命令审批");
  });

  it("emits nothing when the harness has no approval capability", () => {
    const bus = vi.fn();
    const emitted = dispatchApprovalRequests(bus, [notice()], () => async () => ({ kind: "decided", notice: notice(), attempts: 1 }), { approve: false }, NOW);
    expect(emitted).toEqual([]);
    expect(bus).not.toHaveBeenCalled();
  });

  it("emits one request per open notice and skips terminal ones", () => {
    const bus = vi.fn();
    const resolved = notice({ noticeId: "n-2", status: "resolved" });
    const emitted = dispatchApprovalRequests(bus, [notice(), resolved], (entry) => async () => ({ kind: "decided", notice: entry, attempts: 1 }), { approve: true }, NOW);
    expect(emitted).toHaveLength(1);
    expect(bus).toHaveBeenCalledTimes(1);
    expect(bus.mock.calls[0]![0]).toBe("approval/request");
  });
});

describe("aw-approvals: localization", () => {
  it("maps notice kind labels and state copy for both locales", () => {
    const previous = getAwLocale();
    try {
      setAwLocale("en");
      expect(noticeKindLabel({ kind: "command_approval" })).toBe("Command approval");
      expect(noticeKindLabel({ kind: "file_change_approval" })).toBe("File change approval");
      expect(noticeKindLabel({ kind: "permissions" })).toBe("Permission request");
      expect(noticeKindLabel({ kind: "question" })).toBe("Question");
      expect(noticeKindLabel({ kind: " custom_kind " })).toBe("custom_kind");
      expect(approvalStateMessage("resolved")).toBe("This approval has been handled");
      expect(approvalStateMessage("readonly")).toBe("The current Harness does not support approvals (read-only)");
      expect(classifyNoticeError({ code: "host_offline" }).message).toBe(
        "The Host is offline, so the approval cannot be delivered right now. Respond again once it is back.",
      );
      setAwLocale("zh");
      expect(noticeKindLabel({ kind: "command_approval" })).toBe("命令审批");
      expect(approvalStateMessage("resolved")).toBe("该审批已处理");
      expect(classifyNoticeError({ code: "host_offline" }).message).toContain("Host 离线");
    } finally {
      setAwLocale(previous);
    }
  });
});
