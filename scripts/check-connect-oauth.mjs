#!/usr/bin/env node
// Regression check for the Connect page's Android Google hand-off.
//
// It extracts the inline script from connect.html and runs it in a minimal fake
// DOM: PKCE generation and the browser redirect, the deep-link callback and its
// token exchange, state/expiry rejection, the cold-start localStorage path, and
// the old-server fallback. Run with `node scripts/check-connect-oauth.mjs` (also
// part of `make check`).
// Exercises the Connect page's PKCE deep-link flow in a minimal fake DOM.
import { readFileSync } from "node:fs";
import { createHash, webcrypto } from "node:crypto";
import vm from "node:vm";

const CONNECT_HTML = new URL("../src/apps/client/connect.html", import.meta.url).pathname;
const SERVER = "https://aw.test";

function createSandbox({ userAgent, search, storage, invoke, fetchImpl }) {
  const elements = new Map();
  function element(id) {
    if (!elements.has(id)) {
      elements.set(id, {
        id, hidden: false, textContent: "", className: "", value: "", href: "", tagName: "DIV",
        dataset: {}, style: {}, listeners: {}, elements: {},
        addEventListener(type, fn) { (this.listeners[type] ||= []).push(fn); },
        removeEventListener() {},
        dispatch(type, event = {}) { (this.listeners[type] || []).forEach((fn) => fn(event)); },
        removeAttribute() {}, setAttribute() {}, getAttribute() { return null; },
        focus() {}, select() {}, remove() {}, submit() {}, click() { this.dispatch("click"); },
        querySelector() { return null; }, appendChild() {},
      });
    }
    return elements.get(id);
  }
  const document = {
    getElementById: element,
    createElement: () => element("created-" + Math.random()),
    addEventListener() {},
    body: { appendChild() {} },
  };
  const location = {
    search: search || "",
    protocol: "http:", host: "tauri.localhost", origin: "http://tauri.localhost",
    _href: "http://tauri.localhost/connect.html",
    get href() { return this._href; },
    set href(value) { this._href = value; this.navigations.push(value); },
    replace(value) { this._href = value; this.navigations.push(value); },
    assign(value) { this._href = value; this.navigations.push(value); },
    navigations: [],
  };
  const store = {
    data: new Map(Object.entries(storage || {})),
    getItem(key) { return this.data.has(key) ? this.data.get(key) : null; },
    setItem(key, value) { this.data.set(key, String(value)); },
    removeItem(key) { this.data.delete(key); },
    clear() { this.data.clear(); },
  };
  const invokes = [];
  const fetchCalls = [];
  const win = {
    __TAURI_INTERNALS__: invoke === null ? undefined : {
      invoke(command, args) {
        invokes.push({ command, args });
        if (invoke) return invoke(command, args);
        return Promise.resolve(null);
      },
    },
    __WAYSTATION_CLIENT_CONFIG__: { defaultServerUrl: SERVER, googleAndroidClientId: "" },
    location,
    localStorage: store,
    sessionStorage: store,
    navigator: { userAgent },
    crypto: webcrypto,
    addEventListener() {},
    setTimeout: globalThis.setTimeout.bind(globalThis),
    clearTimeout: globalThis.clearTimeout.bind(globalThis),
    console,
    URL, URLSearchParams, TextEncoder, TextDecoder, btoa, atob, fetch: fetchImpl,
  };
  const sandbox = {
    window: win, document, localStorage: store, sessionStorage: store, navigator: win.navigator,
    location, console, fetch: fetchImpl, setTimeout: win.setTimeout, clearTimeout: win.clearTimeout,
    crypto: webcrypto, URL, URLSearchParams, TextEncoder, TextDecoder, btoa, atob,
    Uint8Array, Uint32Array, DataView, Promise, JSON, Math, Date, String, Object, Array, RegExp, Error, Number,
    parseInt, isNaN, encodeURIComponent, decodeURIComponent, undefined,
  };
  sandbox.globalThis = sandbox;
  return { sandbox, win, elements, invokes, fetchCalls, store, location };
}

function loadScript() {
  const html = readFileSync(CONNECT_HTML, "utf8");
  const start = html.indexOf("<script>\n");
  const end = html.lastIndexOf("</script>");
  if (start < 0 || end < 0) throw new Error("script not found");
  return html.slice(start + "<script>".length, end);
}

function sleep(ms) { return new Promise((resolve) => setTimeout(resolve, ms)); }

function base64url(bytes) {
  return Buffer.from(bytes).toString("base64").replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

function challengeFor(verifier) {
  return base64url(createHash("sha256").update(verifier, "utf8").digest());
}

let failures = 0;
function check(label, condition, detail) {
  if (condition) { console.log("ok   " + label); return; }
  failures += 1;
  console.error("FAIL " + label + (detail ? " -- " + detail : ""));
}

function parseJson(value) {
  try { return JSON.parse(value); } catch { return null; }
}

async function startScenario(options) {
  const fetchCalls = [];
  const fetchImpl = (url, init) => {
    fetchCalls.push({ url, init });
    return Promise.resolve({
      ok: options.ok !== false, status: options.status || 200,
      json: () => Promise.resolve(options.body || { next: '/auth/app/boot?ticket=abc' }),
    });
  };
  const env = createSandbox({
    userAgent: options.userAgent || "Mozilla/5.0 (Linux; Android 14; Pixel 8 Build/UP1A; wv) AppleWebKit/537.36",
    search: options.search ?? "?pick=1",
    storage: options.storage || {},
    invoke: (command, args) => {
      if (options.invoke) return options.invoke(command, args);
      return Promise.resolve(null);
    },
    fetchImpl,
  });
  const script = loadScript();
  vm.runInNewContext(script, env.sandbox, { filename: "connect.html" });
  await sleep(10);
  return { ...env, fetchCalls };
}

async function main() {
  // --- start: PKCE is generated and the browser is opened with the params ---
  {
    const env = await startScenario({});
    env.elements.get("google").dispatch("click");
    await sleep(200);
    const open = env.invokes.find((call) => call.command === "open_external");
    check("start opens the system browser", !!open, JSON.stringify(env.invokes));
    const target = open ? new URL(open.args.url) : null;
    check("start targets the Google start endpoint", !!target && target.pathname === "/api/v1/auth/google/start", target && target.href);
    check("start asks for the android app", !!target && target.searchParams.get("app") === "android");
    check("start redirects back to the custom scheme", !!target && target.searchParams.get("redirect_uri") === "waystation://oauth/callback");
    check("start uses S256", !!target && target.searchParams.get("code_challenge_method") === "S256");
    const pending = parseJson(env.store.getItem("waystation.oauthPkce"));
    check("pending PKCE is stored", !!pending && !!pending.verifier && !!pending.state);
    check("state is echoed in the start URL", !!target && !!pending && target.searchParams.get("state") === pending.state);
    check("challenge is the S256 of the verifier", !!target && !!pending && target.searchParams.get("code_challenge") === challengeFor(pending.verifier));
    check("verifier is 43 characters", !!pending && pending.verifier.length === 43, pending && pending.verifier.length);

    // --- callback: exchange the code and navigate to the boot URL ---
    const callback = "waystation://oauth/callback?code=code-1&state=" + encodeURIComponent(pending.state);
    env.sandbox.window.__AW_OAUTH_CALLBACK__(callback);
    await sleep(250);
    check("callback posts the token exchange", env.fetchCalls.length === 1, JSON.stringify(env.fetchCalls.length));
    const call = env.fetchCalls[0];
    const body = call ? JSON.parse(call.init.body) : {};
    check("token exchange hits /api/v1/auth/app/token", !!call && new URL(call.url).pathname === "/api/v1/auth/app/token", call && call.url);
    check("token exchange sends the code", body.code === "code-1");
    check("token exchange sends the verifier", body.code_verifier === pending.verifier);
    check("token exchange sends the client id", body.client_id === "waystation-android");
    check("token exchange uses POST", !!call && call.init.method === "POST");
    check("session navigates to the boot ticket", env.location.navigations.some((value) => value === SERVER + "/auth/app/boot?ticket=abc"), JSON.stringify(env.location.navigations));
    check("pending PKCE is cleared after use", env.store.getItem("waystation.oauthPkce") === null);
    check("server is remembered", env.store.getItem("waystation.serverUrl") === SERVER, env.store.getItem("waystation.serverUrl"));
    check("callback saves the server on the host before navigating",
      env.invokes.some((call) => call.command === "remember_server" && call.args.serverUrl === SERVER),
      JSON.stringify(env.invokes));
  }

  // --- mismatched state is rejected without a network call ---
  {
    const env = await startScenario({});
    env.elements.get("google").dispatch("click");
    await sleep(200);
    const pending = parseJson(env.store.getItem("waystation.oauthPkce"));
    env.sandbox.window.__AW_OAUTH_CALLBACK__("waystation://oauth/callback?code=code-2&state=wrong-state");
    await sleep(100);
    check("mismatched state is rejected", env.fetchCalls.length === 0);
    check("mismatched state message is shown", env.elements.get("message").textContent.includes("不匹配"), env.elements.get("message").textContent);
    check("mismatched state clears the pending verifier", env.store.getItem("waystation.oauthPkce") === null);
  }

  // --- an old server (404) points at the 8-character fallback ---
  {
    const env = await startScenario({ ok: false, status: 404, body: {} });
    env.elements.get("google").dispatch("click");
    await sleep(200);
    const pending = parseJson(env.store.getItem("waystation.oauthPkce"));
    env.sandbox.window.__AW_OAUTH_CALLBACK__("waystation://oauth/callback?code=code-3&state=" + encodeURIComponent(pending.state));
    await sleep(250);
    check("old server offers the code fallback", env.elements.get("message").textContent.includes("8 位登录码"), env.elements.get("message").textContent);
    check("old server does not navigate", env.location.navigations.length === 0, JSON.stringify(env.location.navigations));
  }

  // --- expired pending session is rejected ---
  {
    const env = await startScenario({});
    env.elements.get("google").dispatch("click");
    await sleep(200);
    const pending = parseJson(env.store.getItem("waystation.oauthPkce"));
    pending.at = Date.now() - 11 * 60 * 1000;
    env.store.setItem("waystation.oauthPkce", JSON.stringify(pending));
    env.sandbox.window.__AW_OAUTH_CALLBACK__("waystation://oauth/callback?code=code-4&state=" + encodeURIComponent(pending.state));
    await sleep(100);
    check("expired session is rejected", env.fetchCalls.length === 0);
    check("expired session message is shown", env.elements.get("message").textContent.includes("已过期"), env.elements.get("message").textContent);
  }

  // --- cold start: the shell stored the callback before the page loaded ---
  {
    const verifier = "v".repeat(43);
    const state = "s".repeat(32);
    const env = await startScenario({
      storage: {
        "waystation.serverUrl": SERVER,
        "waystation.oauthPkce": JSON.stringify({ v: 1, verifier, state, server: SERVER, at: Date.now() }),
        "waystation.oauthCallback": "waystation://oauth/callback?code=code-5&state=" + encodeURIComponent(state),
      },
    });
    await sleep(250);
    check("cold start exchanges the stored callback", env.fetchCalls.length === 1, JSON.stringify(env.fetchCalls.length));
    const call = env.fetchCalls[0];
    check("cold start navigates to the boot ticket", env.location.navigations.includes(SERVER + "/auth/app/boot?ticket=abc"), JSON.stringify(env.location.navigations));
    check("cold start removes the stored callback", env.store.getItem("waystation.oauthCallback") === null);
    check("cold start clears the PKCE", env.store.getItem("waystation.oauthPkce") === null);
    void call;
  }

  // --- plain http is allowed only for loopback servers ---
  {
    const env = await startScenario({});
    env.elements.get("server").value = "http://192.168.1.20:8080";
    env.elements.get("saveServer").dispatch("click");
    const message = env.elements.get("message").textContent;
    check("plain http to a LAN server is rejected", message.includes("https://"), message);
    check("rejected http server is not stored", env.store.getItem("waystation.serverUrl") === null,
      String(env.store.getItem("waystation.serverUrl")));
  }
  {
    const env = await startScenario({});
    env.elements.get("server").value = "http://127.0.0.1:8080";
    env.elements.get("saveServer").dispatch("click");
    check("loopback 127.0.0.1 http is allowed",
      env.store.getItem("waystation.serverUrl") === "http://127.0.0.1:8080",
      String(env.store.getItem("waystation.serverUrl")));
  }
  {
    const env = await startScenario({});
    env.elements.get("server").value = "http://localhost:9000";
    env.elements.get("saveServer").dispatch("click");
    check("localhost http is allowed",
      env.store.getItem("waystation.serverUrl") === "http://localhost:9000",
      String(env.store.getItem("waystation.serverUrl")));
  }
  {
    const env = await startScenario({});
    env.elements.get("server").value = "http://[::1]:8080";
    env.elements.get("saveServer").dispatch("click");
    check("IPv6 loopback http is rejected to match the Android policy",
      env.store.getItem("waystation.serverUrl") === null,
      String(env.store.getItem("waystation.serverUrl")));
  }
  {
    const env = await startScenario({});
    env.elements.get("server").value = "192.168.1.20:8080";
    env.elements.get("saveServer").dispatch("click");
    check("bare LAN host defaults to https",
      env.store.getItem("waystation.serverUrl") === "https://192.168.1.20:8080",
      String(env.store.getItem("waystation.serverUrl")));
  }
  {
    const env = await startScenario({ storage: { "waystation.serverUrl": "http://192.168.1.20:8080" } });
    check("stored plain-http LAN server is rejected on load",
      env.elements.get("message").textContent.includes("https://"),
      env.elements.get("message").textContent);
  }

  // --- automatic resume authorizes the shell hand-off without persisting a server ---
  {
    const env = await startScenario({ search: "", storage: { "waystation.serverUrl": SERVER } });
    await sleep(900);
    const resumeIndex = env.invokes.findIndex((call) => call.command === "remember_resume_server" && call.args.serverUrl === SERVER);
    const authorizeIndex = env.invokes.findIndex((call) => call.command === "authorize_navigation" && call.args.serverUrl === SERVER);
    check("auto resume remembers the resume origin in the shell", resumeIndex >= 0, JSON.stringify(env.invokes));
    check("auto resume authorizes the target server",
      authorizeIndex >= 0,
      JSON.stringify(env.invokes));
    check("auto resume remembers before authorizing the target server",
      resumeIndex >= 0 && authorizeIndex > resumeIndex,
      JSON.stringify(env.invokes));
    check("auto resume does not persist the server",
      !env.invokes.some((call) => call.command === "remember_server"),
      JSON.stringify(env.invokes.map((call) => call.command)));
    check("auto resume navigates through the login route",
      env.location.navigations.some((value) => value.startsWith(SERVER + "/login")),
      JSON.stringify(env.location.navigations));
  }

  // --- a query-supplied server cannot trigger auto-continue or trust changes ---
  {
    const env = await startScenario({
      search: "?server=" + encodeURIComponent("https://evil.example"),
      storage: {},
    });
    await sleep(900);
    check("query server never triggers auto resume",
      env.location.navigations.length === 0,
      JSON.stringify(env.location.navigations));
    check("query server never grants shell navigation trust",
      !env.invokes.some((call) => call.command === "authorize_navigation" || call.command === "remember_resume_server"),
      JSON.stringify(env.invokes));
    check("query server is not stored",
      env.store.getItem("waystation.serverUrl") === null,
      String(env.store.getItem("waystation.serverUrl")));
  }

  // --- rejected shell navigation trust aborts auto resume and stays on Connect ---
  {
    const env = await startScenario({
      search: "",
      storage: { "waystation.serverUrl": SERVER },
      invoke: (command) => {
        if (command === "authorize_navigation") return Promise.reject(new Error("denied"));
        return Promise.resolve(null);
      },
    });
    await sleep(1000);
    check("rejected navigation trust prevents auto resume navigation",
      env.location.navigations.length === 0,
      JSON.stringify(env.location.navigations));
    check("rejected navigation trust shows a message",
      env.elements.get("message").textContent.includes("导航授权"),
      env.elements.get("message").textContent);
  }

  // --- explicit save records a resume origin, and registration persists the server ---
  {
    const saved = "https://saved.example";
    const env = await startScenario({ search: "?pick=1", storage: {} });
    env.elements.get("server").value = saved;
    env.elements.get("saveServer").dispatch("click");
    await sleep(30);
    check("explicit save stores the server address",
      env.store.getItem("waystation.serverUrl") === saved,
      String(env.store.getItem("waystation.serverUrl")));
    check("explicit save grants a shell resume origin without configuring Connector",
      env.invokes.some((call) => call.command === "remember_resume_server" && call.args.serverUrl === saved) &&
        !env.invokes.some((call) => call.command === "remember_server"),
      JSON.stringify(env.invokes));
  }
  {
    const env = await startScenario({ search: "?pick=1", storage: {} });
    env.elements.get("register").dispatch("click", { preventDefault() {} });
    await sleep(60);
    check("registration persists the server in local storage",
      env.store.getItem("waystation.serverUrl") === SERVER,
      String(env.store.getItem("waystation.serverUrl")));
    const remember = env.invokes.findIndex((call) => call.command === "remember_server" && call.args.serverUrl === SERVER);
    const authorize = env.invokes.findIndex((call) => call.command === "authorize_navigation" && call.args.serverUrl === SERVER);
    check("registration remembers the server before authorizing navigation",
      remember >= 0 && authorize > remember,
      JSON.stringify(env.invokes));
    check("registration navigates to the register page",
      env.location.navigations.includes(SERVER + "/register"),
      JSON.stringify(env.location.navigations));
  }

  // --- the desktop shell opens Google in the system browser, never in the webview ---
  {
    const env = await startScenario({
      userAgent: "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36",
    });
    env.elements.get("google").dispatch("click");
    await sleep(200);
    check("desktop Google sign-in opens the system browser",
      env.invokes.some((call) => call.command === "open_external" && String(call.args.url).includes("/api/v1/auth/google/start?app=desktop")),
      JSON.stringify(env.invokes));
    check("desktop Google sign-in never navigates the webview to Google",
      !env.location.navigations.some((value) => /google/i.test(value)),
      JSON.stringify(env.location.navigations));
  }

  // --- callback parsing edge cases ---
  {
    const env = await startScenario({});
    const handler = env.sandbox.window.__AW_OAUTH_CALLBACK__;
    const before = env.elements.get("message").textContent;
    handler("https://evil.example/callback?code=x&state=y");
    await sleep(50);
    check("foreign URL is ignored", env.fetchCalls.length === 0);
    check("foreign URL shows an error", env.elements.get("message").textContent !== before);
  }

  if (failures > 0) process.exit(1);
  console.log("all connect page checks passed");
}

main().catch((error) => { console.error(error); process.exit(1); });
