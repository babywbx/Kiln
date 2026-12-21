import assert from "node:assert/strict";
import test from "node:test";

import { api, clearSession, createSessionClient, hasSession, loadSession, remembersSession, saveSession } from "../modules/httpserver/admin/assets/core/api.js";
import { configureRouter, navigate, registerRoute } from "../modules/httpserver/admin/assets/core/router.js";
import { resolveAdminRoute } from "../modules/httpserver/admin/assets/core/route-model.js";
import { errorSummary } from "../modules/httpserver/admin/assets/core/session-error.js";
import { isValidSourceURL, resolveSourceFields } from "../modules/httpserver/admin/assets/core/source-url.js";
import { resetStore, sessionFor, store, upstreamBase } from "../modules/httpserver/admin/assets/core/store.js";
import { audioTrackLabel, choiceFromSelection, customSelector, selectorForTrack, trackSummary, videoTrackLabel } from "../modules/httpserver/admin/assets/core/track-options.js";
import { classifyLoginError, validateCredentials } from "../modules/httpserver/admin/assets/views/login-model.js";
import { FakeBroadcastChannel, createMemoryStorage, withBrowserGlobals } from "./helpers/admin-test-harness.mjs";

async function flushMicrotasks(rounds = 8) {
  for (let i = 0; i < rounds; i += 1) await Promise.resolve();
}

async function advanceTimers(t, ms) {
  await flushMicrotasks();
  t.mock.timers.tick(ms);
  await flushMicrotasks();
}

test("admin reads retry transient failures without retrying writes", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const responses = [];
  let calls = 0;
  withBrowserGlobals(t, {
    fetch: async () => {
      calls += 1;
      const response = new Response(JSON.stringify(calls < 3 ? { error: { message: "retry" } } : { ok: true }), {
        status: calls < 3 ? 503 : 200,
        headers: { "Content-Type": "application/json" },
      });
      responses.push(response);
      return response;
    },
  });

  const pendingRead = api("/read");
  await advanceTimers(t, 200);
  await advanceTimers(t, 600);
  assert.deepEqual(await pendingRead, { ok: true });
  assert.equal(calls, 3);
  assert.equal(responses[0].bodyUsed, true);

  calls = 0;
  globalThis.fetch = async () => {
    calls += 1;
    return new Response(JSON.stringify({ error: { message: "unavailable" } }), {
      status: 503,
      headers: { "Content-Type": "application/json" },
    });
  };
  await assert.rejects(api("/write", { method: "POST", body: "{}" }), (error) => error.status === 503);
  assert.equal(calls, 1);
});

test("admin read retries preserve navigation aborts", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  withBrowserGlobals(t, { fetch: async () => { throw new TypeError("offline"); } });

  const controller = new AbortController();
  const pending = api("/read", { signal: controller.signal });
  await flushMicrotasks();
  controller.abort();
  await assert.rejects(pending, (error) => error.name === "AbortError");
});

test("admin session supports remembered and tab-scoped bearer fallbacks", (t) => {
  withBrowserGlobals(t, { window: { localStorage: createMemoryStorage(), sessionStorage: createMemoryStorage() } });
  t.after(() => clearSession({ broadcast: false }));

  saveSession("remembered", "2999-01-01T00:00:00Z", true);
  assert.equal(remembersSession(), true);
  assert.equal(hasSession(), true);
  assert.equal(loadSession(), "remembered");

  saveSession("tab-only", "2999-01-01T00:00:00Z", false);
  assert.equal(remembersSession(), false);
  assert.equal(loadSession(), "tab-only");
  clearSession();
  assert.equal(hasSession(), false);
});

test("admin session tolerates blocked web storage", (t) => {
  const blocked = {};
  Object.defineProperties(blocked, {
    localStorage: { get: () => { throw new Error("blocked"); } },
    sessionStorage: { get: () => { throw new Error("blocked"); } },
  });
  withBrowserGlobals(t, { window: blocked });
  t.after(() => clearSession({ broadcast: false }));

  assert.doesNotThrow(() => saveSession("cookie-backed", "2999-01-01T00:00:00Z", false));
  assert.equal(hasSession(), true);
  assert.equal(remembersSession(), false);
  assert.doesNotThrow(clearSession);
});

test("a new tab waits for a shared session only when another tab signed in", (t) => {
  FakeBroadcastChannel.reset();
  withBrowserGlobals(t, { BroadcastChannel: FakeBroadcastChannel, fetch: async () => new Response("{}", { status: 401 }) });
  const sharedLocalStorage = createMemoryStorage();
  const tabs = [];
  t.after(() => {
    for (const tab of tabs) tab.dispose();
    FakeBroadcastChannel.reset();
  });
  const openTab = () => {
    const tab = createSessionClient({
      window: { BroadcastChannel: FakeBroadcastChannel, localStorage: sharedLocalStorage, sessionStorage: createMemoryStorage() },
    });
    tabs.push(tab);
    return tab;
  };

  const first = openTab();
  assert.equal(openTab().mayShareSession(), false);
  first.saveSession("tab-only", "2999-01-01T00:00:00Z", false);
  assert.equal(first.mayShareSession(), false);
  assert.equal(openTab().mayShareSession(), true);
  first.clearSession();
  assert.equal(openTab().mayShareSession(), false);
  first.saveSession("expired", "2000-01-01T00:00:00Z", false);
  assert.equal(openTab().mayShareSession(), false);
  assert.equal(createSessionClient({ window: { localStorage: sharedLocalStorage, sessionStorage: createMemoryStorage() }, channel: null }).mayShareSession(), false);
});

function jwt(iat, label) {
  return `header.${Buffer.from(JSON.stringify({ iat, label })).toString("base64url")}.signature`;
}

test("admin tabs validate shared sessions and never revive a signed-out session", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  FakeBroadcastChannel.reset();
  const olderToken = jwt(100, "older-valid");
  const newerToken = jwt(300, "newer-valid");
  const newerInvalidToken = jwt(200, "newer-invalid");
  const requests = [];

  withBrowserGlobals(t, {
    BroadcastChannel: FakeBroadcastChannel,
    fetch: async (_url, options = {}) => {
      const authorization = options.headers instanceof Headers
        ? options.headers.get("Authorization") || ""
        : options.headers?.Authorization || "";
      requests.push(authorization);
      const valid = authorization === `Bearer ${olderToken}` || authorization === `Bearer ${newerToken}`;
      return new Response(JSON.stringify({ role: valid ? "admin" : "user" }), {
        status: valid ? 200 : 401,
        headers: { "Content-Type": "application/json" },
      });
    },
  });

  const sharedLocalStorage = createMemoryStorage();
  const tabs = [];
  t.after(() => {
    for (const tab of tabs) tab.dispose();
    FakeBroadcastChannel.reset();
  });
  const openTab = () => {
    const tab = createSessionClient({
      window: { BroadcastChannel: FakeBroadcastChannel, localStorage: sharedLocalStorage, sessionStorage: createMemoryStorage() },
    });
    tabs.push(tab);
    return tab;
  };

  const first = openTab();
  const second = openTab();
  let secondAvailable = 0;
  second.setSessionAvailableHandler(() => { secondAvailable += 1; });

  first.saveSession(olderToken, "2999-01-01T00:00:00Z", false);
  await flushMicrotasks();
  assert.equal(second.hasSession(), true);
  assert.equal(secondAvailable, 1);

  const third = openTab();
  const thirdShared = third.requestSharedSession(10);
  await advanceTimers(t, 10);
  assert.equal(await thirdShared, true);
  assert.equal(third.hasSession(), true);

  second.saveSession(newerInvalidToken, "2999-01-01T00:00:00Z", false);
  await flushMicrotasks();
  const fourth = openTab();
  const fourthShared = fourth.requestSharedSession(10);
  await advanceTimers(t, 10);
  assert.equal(await fourthShared, true);
  assert.equal(fourth.hasSession(), true);

  let externalLogouts = 0;
  third.setExternalLogoutHandler(() => { externalLogouts += 1; });
  first.clearSession();
  await flushMicrotasks();
  assert.equal(third.hasSession(), false);
  assert.equal(externalLogouts, 1);

  first.saveSession(olderToken, "2999-01-01T00:00:00Z", false);
  await flushMicrotasks();
  const fifth = openTab();
  let fifthAvailable = 0;
  fifth.setSessionAvailableHandler(() => { fifthAvailable += 1; });
  FakeBroadcastChannel.delayFor = (message) => (message.type === "session" ? 30 : 0);
  const fifthShared = fifth.requestSharedSession(5);
  await advanceTimers(t, 5);
  assert.equal(await fifthShared, false);
  first.clearSession();
  await advanceTimers(t, 30);
  await advanceTimers(t, 80);
  assert.equal(fifth.hasSession(), false);
  assert.equal(fifthAvailable, 0);

  FakeBroadcastChannel.delayFor = (message) => (message.type === "signed-in" ? 30 : 0);
  const sixth = openTab();
  first.saveSession(olderToken, "2999-01-01T00:00:00Z", false);
  first.clearSession();
  await advanceTimers(t, 50);
  assert.equal(sixth.hasSession(), false);

  first.clearSession();
  await flushMicrotasks();
  const seventh = openTab();
  FakeBroadcastChannel.delayFor = (message) => (message.type === "signed-in" && message.token === olderToken ? 30 : 0);
  first.saveSession(olderToken, "2999-01-01T00:00:00Z", false);
  second.saveSession(newerToken, "2999-01-01T00:00:00Z", false);
  await advanceTimers(t, 50);
  assert.equal(seventh.hasSession(), true, JSON.stringify(requests));
  requests.length = 0;
  await seventh.api("/probe", { suppressUnauthorized: true });
  assert.deepEqual(requests, [`Bearer ${newerToken}`]);

  requests.length = 0;
  const raw = await seventh.api("/playlist.m3u", { rawText: true });
  assert.equal(raw, JSON.stringify({ role: "admin" }));
  assert.deepEqual(requests, [`Bearer ${newerToken}`]);
});

const sections = new Set(["overview", "channels", "epg", "access", "egress", "settings"]);

test("admin routes canonicalize roots and preserve valid deep links", () => {
  assert.deepEqual(resolveAdminRoute("/admin", "", sections), { section: "overview", id: "", query: "", url: "/admin/overview" });
  assert.deepEqual(resolveAdminRoute("/admin/", "", sections), { section: "overview", id: "", query: "", url: "/admin/overview" });
  assert.deepEqual(resolveAdminRoute("/admin/channels/news%20hd/", "?from=list", sections), {
    section: "channels", id: "news hd", query: "?from=list", url: "/admin/channels/news%20hd?from=list",
  });
});

test("admin routes reject unknown sections and extra path segments", () => {
  for (const pathname of ["/not-admin", "/admin/not-a-route", "/admin/overview/extra", "/admin/settings/extra", "/admin/channels/news/extra", "/admin/channels/%E0%A4%A"]) {
    assert.equal(resolveAdminRoute(pathname, "?ignored=true", sections).url, "/admin/overview", pathname);
  }
});

test("channel creation uses query state outside the channel id namespace", () => {
  const route = resolveAdminRoute("/admin/channels", "?new=1", sections);
  assert.equal(route.section, "channels");
  assert.equal(route.id, "");
  assert.equal(route.url, "/admin/channels?new=1");

  const detail = resolveAdminRoute("/admin/channels/news", "?new=1", sections);
  assert.equal(detail.id, "news");
  assert.equal(detail.query, "");
  assert.equal(detail.url, "/admin/channels/news");
});

test("accepts complete HTTP media URLs", () => {
  assert.equal(isValidSourceURL(" https://media.example/live/index.m3u8?token=abc "), true);
  assert.equal(isValidSourceURL("http://127.0.0.1:8080/live/manifest.mpd"), true);
});

test("rejects unsupported or incomplete source URLs", () => {
  assert.equal(isValidSourceURL("/live/index.m3u8"), false);
  assert.equal(isValidSourceURL("ftp://media.example/live/index.m3u8"), false);
  assert.equal(isValidSourceURL("https://media.example/live/index.m3u8#part"), false);
});

test("keeps matching legacy upstreams so shared headers remain effective", () => {
  assert.deepEqual(
    resolveSourceFields("https://origin.example/api/live/index.m3u8?token=one", [
      { id: "root", base_url: "https://origin.example" },
      { id: "api", base_url: "https://origin.example/api" },
    ]),
    { sourceURL: "", upstream: "api", path: "/live/index.m3u8?token=one" },
  );
  assert.deepEqual(resolveSourceFields("https://other.example/live.m3u8", []), {
    sourceURL: "https://other.example/live.m3u8", upstream: "", path: "",
  });
});

test("track labels expose resolution, frame rate, language, channels, and bitrate", () => {
  assert.equal(videoTrackLabel({ width: 3840, height: 2160, frame_rate: 50, codec: "hvc1", bandwidth: 15_200_000 }), "3840×2160 · 50 fps · HVC1 · 15.2 Mbps");
  assert.equal(audioTrackLabel({ language: "yue", roles: ["main"], channels: 6, codec: "mp4a.40.2", bandwidth: 192_000 }), "yue · main · 6 声道 · MP4A.40.2 · 192 kbps");
});

test("discovered and custom selections serialize without losing representation identity", () => {
  const track = { key: "trk_demo", adaptation_set_id: "video-main", representation_id: "v-1080p50", height: 1080, frame_rate_raw: "50" };
  assert.deepEqual(selectorForTrack(track), {
    key: "trk_demo", adaptation_set_id: "video-main", representation_id: "v-1080p50",
    language: "", role: "", codec: "", height: 1080, frame_rate: "50",
  });
  assert.deepEqual(customSelector(" custom-v "), { representation_id: "custom-v" });
  assert.equal(choiceFromSelection("video", { mode: "cap", track: { key: "trk_demo" } }), "cap|trk_demo");
});

test("inspection summary is compact and immediately scannable", () => {
  assert.equal(trackSummary({ dynamic: true, videos: [{}, {}], audios: [{}], subtitles: [{}, {}, {}] }), "DASH LIVE · 2 画质 · 1 音轨 · 3 字幕");
});

test("validateCredentials reports each missing field without accepting whitespace usernames", () => {
  assert.deepEqual(validateCredentials("", ""), { usernameError: "login.error.usernameRequired", passwordError: "login.error.passwordRequired", focus: "username" });
  assert.deepEqual(validateCredentials("admin", ""), { usernameError: "", passwordError: "login.error.passwordRequired", focus: "password" });
  assert.equal(validateCredentials("   ", "secret")?.focus, "username");
  assert.equal(validateCredentials("admin", "secret"), null);
});

test("classifyLoginError maps stable status and codes without using backend messages", () => {
  assert.deepEqual(classifyLoginError({ status: 401, code: "unauthorized", message: "sentinel" }), {
    key: "login.error.invalidCredentials", clearPassword: true, invalidFields: ["username", "password"], focus: "password",
  });
  assert.equal(classifyLoginError({ status: 429, code: "too_many_requests" }).key, "login.error.rateLimited");
  assert.equal(classifyLoginError({ status: 400, code: "invalid_request" }).key, "login.error.invalidRequest");
  assert.equal(classifyLoginError({ status: 403, code: "forbidden" }).key, "login.error.accessDenied");
  assert.equal(classifyLoginError({ status: 503, code: "unavailable" }).key, "login.error.serviceUnavailable");
  assert.equal(classifyLoginError({ status: 500, code: "internal" }).key, "login.error.serverError");
  assert.equal(classifyLoginError(new TypeError("Failed to fetch")).key, "login.error.networkError");
  assert.equal(classifyLoginError(new Error("sentinel")).key, "login.error.unknown");
});

test("the summary keeps the head of a wrapped go error", () => {
  assert.equal(errorSummary("engine=native but the source cannot be served natively: fetch manifest: remote error: tls: handshake failure"), "engine=native but t…");
  assert.equal(errorSummary("upstream timeout"), "upstream timeout");
  assert.equal(errorSummary(""), "");
});

test("a url inside the error never becomes the summary", () => {
  assert.equal(errorSummary(`Get "https://cdn.example.com/index.mpd": timeout`), `Get "https://cdn.ex…`);
});

test("store indexes sessions and upstreams in O(1) and refreshes on snapshot updates", (t) => {
  t.after(() => resetStore());
  store.status = { sessions: [{ channel_id: "news", state: "running" }, { channel_id: "sports", state: "starting" }] };
  store.upstreams = [{ id: "origin-a", base_url: "https://a.example" }];
  assert.equal(sessionFor("sports")?.state, "starting");
  assert.equal(sessionFor("missing"), null);
  assert.equal(upstreamBase("origin-a"), "https://a.example");
  assert.equal(upstreamBase("missing"), "");

  store.status = { sessions: [{ channel_id: "sports", state: "failed" }] };
  store.upstreams = [{ id: "origin-b", base_url: "https://b.example" }];
  assert.equal(sessionFor("news"), null);
  assert.equal(sessionFor("sports")?.state, "failed");
  assert.equal(upstreamBase("origin-a"), "");
  assert.equal(upstreamBase("origin-b"), "https://b.example");
});

test("router teardown closes open modals on route navigation", async (t) => {
  let teardowns = 0;
  const currentLoc = { pathname: "/admin/overview", search: "" };
  const applyUrl = (_state, _title, url) => {
    const [pathname, search = ""] = url.split("?");
    currentLoc.pathname = pathname;
    currentLoc.search = search ? `?${search}` : "";
  };
  withBrowserGlobals(t, {
    location: currentLoc,
    history: { pushState: applyUrl, replaceState: applyUrl },
    window: { scrollTo() {} },
  });
  registerRoute("overview", async () => "overview-node");
  registerRoute("channels", async () => "channels-node");
  configureRouter({
    outlet: { replaceChildren() {}, scrollTop: 0 },
    onTeardown: () => { teardowns += 1; },
    isAuthenticated: () => true,
  });
  await navigate("/admin/channels");
  assert.equal(teardowns, 1);
  assert.equal(currentLoc.pathname, "/admin/channels");
});
