import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";
import { runInNewContext } from "node:vm";

import { startPreview } from "../modules/httpserver/admin/assets/core/preview-player.js";
import { modalLifecycle } from "../modules/httpserver/admin/assets/core/modal-lifecycle.js";

const source = "/v1/play/news/index.m3u8";

test("replacing an open dialog retires only the previous preview", () => {
  const dialog = Object.assign(new EventTarget(), { open: true });
  const modal = modalLifecycle();
  const retired = [];
  modal.replace(dialog, () => retired.push(1));
  modal.replace(dialog, () => retired.push(2));
  assert.deepEqual(retired, [1]);
  dialog.open = false;
  dialog.dispatchEvent(new Event("close"));
  dialog.dispatchEvent(new Event("close"));
  assert.deepEqual(retired, [1, 2]);
});

test("a queued close event cannot destroy a newly opened preview", () => {
  const dialog = Object.assign(new EventTarget(), {
    open: true,
    close() { this.open = false; },
  });
  const modal = modalLifecycle();
  const retired = [];
  modal.replace(dialog, () => retired.push(1));
  modal.close();
  modal.replace(dialog, () => retired.push(2));
  dialog.open = true;
  dialog.dispatchEvent(new Event("close"));
  assert.deepEqual(retired, [1]);
  modal.close();
  assert.deepEqual(retired, [1, 2]);
});

test("the bundled player exposes the live reload and append limits", async () => {
  const browser = {};
  const bundle = new URL("../modules/httpserver/admin/assets/third_party/hls.min.js", import.meta.url);
  runInNewContext(await readFile(bundle, "utf8"), browser);
  assert.ok("liveMaxUnchangedPlaylistRefresh" in browser.Hls.DefaultConfig);
  assert.ok("appendTimeout" in browser.Hls.DefaultConfig);
});

function fixture(t) {
  const scripts = [];
  const players = [];
  const failures = [];
  const previous = { document: globalThis.document, window: globalThis.window };
  t.after(() => Object.assign(globalThis, previous));
  globalThis.document = {
    createElement: () => ({ remove() { this.removed = true; } }),
    head: { append: (script) => scripts.push(script) },
  };
  globalThis.window = {};
  class Hls {
    static isSupported = () => true;
    static Events = { ERROR: "error" };
    static ErrorTypes = { NETWORK_ERROR: "network", MEDIA_ERROR: "media" };

    constructor(options) {
      this.options = options;
      this.startLoad = t.mock.fn();
      this.recoverMediaError = t.mock.fn();
      this.destroy = t.mock.fn();
      players.push(this);
    }

    on(event, callback) { this[event] = callback; }
    loadSource(url) { this.source = url; }
    attachMedia(video) { this.video = video; }
  }

  function open() {
    const controller = new AbortController();
    const video = Object.assign(new EventTarget(), { isConnected: true });
    const ready = startPreview(video, source, controller.signal, (message) => failures.push(message));
    return { video, ready, close: () => controller.abort() };
  }
  return { scripts, players, failures, Hls, open };
}

test("closing a preview during a shared HLS load never starts the closed player", async (t) => {
  const { scripts, players, Hls, open } = fixture(t);
  const closed = open();
  closed.close();
  const active = open();
  assert.equal(scripts.length, 1);
  window.Hls = Hls;
  scripts[0].onload();
  await Promise.all([closed.ready, active.ready]);
  assert.equal(players.length, 1);
  assert.equal(players[0].video, active.video);
  assert.equal(players[0].source, source);
  active.close();
  assert.equal(players[0].destroy.mock.callCount(), 1);
});

test("a failed HLS script load can be retried by opening another preview", async (t) => {
  const { scripts, players, failures, Hls, open } = fixture(t);
  const first = open();
  scripts[0].onerror();
  await first.ready;
  assert.equal(failures.length, 1);
  assert.equal(scripts[0].removed, true);
  first.close();
  const second = open();
  assert.equal(scripts.length, 2);
  window.Hls = Hls;
  scripts[1].onload();
  await second.ready;
  assert.equal(players.length, 1);
  second.close();
});

test("a preview removed from the dialog ignores a late script failure", async (t) => {
  const { scripts, players, failures, open } = fixture(t);
  const preview = open();
  preview.video.isConnected = false;
  scripts[0].onload();
  await preview.ready;
  assert.equal(players.length, 0);
  assert.equal(failures.length, 0);
});

test("fatal playback errors cannot restart loading indefinitely", async (t) => {
  const { players, failures, Hls, open } = fixture(t);
  window.Hls = Hls;
  const preview = open();
  await preview.ready;
  const [player] = players;
  assert.ok(Number.isFinite(player.options.liveMaxUnchangedPlaylistRefresh));
  assert.ok(Number.isFinite(player.options.appendTimeout));
  player.error("error", { type: "network", fatal: false });
  assert.equal(failures.length, 0);
  for (let i = 0; i < 3; i++) player.error("error", { type: "network", fatal: true });
  assert.equal(player.startLoad.mock.callCount(), 1);
  preview.close();
  assert.equal(player.destroy.mock.callCount(), 1);
});

test("successful playback allows a later recovery, closing ends all retries", async (t) => {
  const { players, Hls, open } = fixture(t);
  window.Hls = Hls;
  const preview = open();
  await preview.ready;
  const [player] = players;
  player.error("error", { type: "network", fatal: true });
  preview.video.dispatchEvent(new Event("playing"));
  player.error("error", { type: "media", fatal: true });
  assert.equal(player.startLoad.mock.callCount(), 1);
  assert.equal(player.recoverMediaError.mock.callCount(), 1);
  preview.close();
  player.error("error", { type: "network", fatal: true });
  assert.equal(player.startLoad.mock.callCount(), 1);
  assert.equal(player.destroy.mock.callCount(), 1);
});
