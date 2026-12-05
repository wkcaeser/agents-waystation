import { execFileSync } from "node:child_process";
import { mkdirSync } from "node:fs";
import { dirname } from "node:path";
import { request, type APIRequestContext } from "@playwright/test";
import { ACCOUNT_PATH, BASE_URL, SEED, STORAGE_STATE } from "./support/config";
import { readAccount, type SessionRow } from "./support/helpers";

const MOCK_HEALTH = process.env.E2E_MOCK_HEALTH ?? "http://127.0.0.1:18090/healthz";
const DSH_WEB = process.env.E2E_DSH_WEB ?? "http://127.0.0.1:3082/";

async function expectReady(name: string, url: string, accepted = [200]): Promise<void> {
  const response = await fetch(url, { redirect: "manual", signal: AbortSignal.timeout(3000) });
  if (!accepted.includes(response.status)) {
    throw new Error(`${name} is not ready: HTTP ${response.status} (${url})`);
  }
}

/** Seed the deterministic v2 sessions directly into the isolated test database. */
function seedV2Sessions(): void {
  const output = execFileSync(process.execPath, ["scripts/seed-v2-events.mjs"], {
    cwd: process.cwd(),
    encoding: "utf8",
    timeout: 120_000,
  });
  const summary = JSON.parse(output.trim().split("\n").at(-1) ?? "{}") as {
    longSession?: { events?: number };
  };
  if (summary.longSession?.events === undefined) {
    throw new Error(`seed-v2-events.mjs did not report the long session: ${output.slice(0, 500)}`);
  }
  console.log(`[global-setup] seeded ${summary.longSession.events} conversation events`);
}

async function waitForMockSession(api: APIRequestContext): Promise<SessionRow[]> {
  const deadline = Date.now() + 90_000;
  let rows: SessionRow[] = [];
  while (Date.now() < deadline) {
    const response = await api.get(`${BASE_URL}/api/v1/sessions`);
    if (response.status() === 200) {
      const body = (await response.json()) as { sessions?: SessionRow[] };
      rows = body.sessions ?? [];
      if (rows.some((row) => row.harnessKind === "mock")) return rows;
    }
    await new Promise((resolve) => setTimeout(resolve, 2000));
  }
  throw new Error(
    "no mock-harness session after 90s; start the connector with WAYSTATION_MOCK_HARNESS=1 " +
      "(v2 is the only protocol; scripts/e2e-stack.sh up)",
  );
}

/**
 * Fail fast before any Chromium starts when the shared stack is unhealthy.
 * The stack itself is owned by scripts/e2e-stack.sh; this setup never starts or
 * stops it. It does log in via REST (test account), persist a storageState for the
 * browser contexts, and ensure the synthetic v2 sessions exist.
 */
export default async function globalSetup(): Promise<void> {
  mkdirSync(dirname(STORAGE_STATE), { recursive: true });
  await expectReady("server /readyz", `${BASE_URL}/readyz`);
  await expectReady("mock LLM /healthz", MOCK_HEALTH);
  await expectReady("DSH Web :3082", DSH_WEB, [200, 303, 401]);

  const account = readAccount();
  const api = await request.newContext({ baseURL: BASE_URL });
  try {
    let login = await api.post("/api/v1/auth/login", {
      data: {
        email: account.email,
        password: account.password,
        deviceId: `e2e-v2-setup-${Date.now().toString(36)}`,
        deviceName: "e2e v2 setup",
        platform: "web",
      },
    });
    if (!login.ok()) throw new Error(`REST login failed: HTTP ${login.status()} ${(await login.text()).slice(0, 200)}`);
    await api.storageState({ path: STORAGE_STATE });
    console.log("[global-setup] REST login ok, storageState written for e2e/v2");

    seedV2Sessions();
    const rows = await waitForMockSession(api);
    for (const id of [SEED.longSessionId, SEED.shortSessionId, SEED.oneTurnSessionId, SEED.emptySessionId]) {
      if (!rows.some((row) => row.id === id)) {
        throw new Error(
          `seeded session ${id} is not visible through the REST catalog; is ${ACCOUNT_PATH} the stack account?`,
        );
      }
    }
    const hosts = (await (await api.get(`${BASE_URL}/api/v1/hosts`)).json()) as { hosts?: { online?: boolean }[] };
    if (!(hosts.hosts ?? []).some((host) => host.online === true)) {
      throw new Error("no online host; connector is down (scripts/e2e-stack.sh status)");
    }
    console.log(
      `[global-setup] stack healthy: server ${BASE_URL}, mock :18090, dsh :3082, ` +
        `${rows.length} REST sessions, ${SEED.longTurns} long-history turns`,
    );
  } finally {
    await api.dispose();
  }
}
