import { readdir, readFile } from "node:fs/promises";
import path from "node:path";

export const repoRoot = path.resolve(import.meta.dirname, "../..");
export const assetsRoot = path.join(repoRoot, "modules/httpserver/admin/assets");

const repoFileCache = new Map();
let adminJSFilesPromise = null;

export function readRepoFile(relPath) {
  const normalized = path.normalize(relPath);
  let pending = repoFileCache.get(normalized);
  if (!pending) {
    pending = readFile(path.join(repoRoot, normalized), "utf8");
    repoFileCache.set(normalized, pending);
  }
  return pending;
}

export function readAsset(relPath) {
  return readRepoFile(path.join("modules/httpserver/admin/assets", relPath));
}

async function scanJSFiles(dir) {
  const entries = await readdir(dir, { withFileTypes: true });
  const nested = await Promise.all(entries.map((entry) => {
    if (entry.name === "third_party") return [];
    const fullPath = path.join(dir, entry.name);
    if (entry.isDirectory()) return scanJSFiles(fullPath);
    return entry.isFile() && entry.name.endsWith(".js") ? [path.relative(assetsRoot, fullPath)] : [];
  }));
  return nested.flat().sort();
}

export async function listAdminJSFiles() {
  adminJSFilesPromise ??= scanJSFiles(assetsRoot);
  const relPaths = await adminJSFilesPromise;
  return Promise.all(relPaths.map(async (relPath) => ({
    relPath,
    absPath: path.join(assetsRoot, relPath),
    source: await readAsset(relPath),
  })));
}

export function createMemoryStorage(initial = {}) {
  const values = new Map(Object.entries(initial).map(([k, v]) => [k, String(v)]));
  return {
    getItem: (key) => values.get(key) ?? null,
    setItem: (key, value) => values.set(key, String(value)),
    removeItem: (key) => values.delete(key),
  };
}

export class FakeBroadcastChannel {
  static channels = new Set();
  static delayFor = () => 0;

  static reset() {
    FakeBroadcastChannel.channels.clear();
    FakeBroadcastChannel.delayFor = () => 0;
  }

  constructor() {
    this.listeners = new Set();
    FakeBroadcastChannel.channels.add(this);
  }

  addEventListener(type, listener) { if (type === "message") this.listeners.add(listener); }
  removeEventListener(type, listener) { if (type === "message") this.listeners.delete(listener); }
  close() { this.listeners.clear(); FakeBroadcastChannel.channels.delete(this); }

  postMessage(data) {
    for (const channel of FakeBroadcastChannel.channels) {
      if (channel === this) continue;
      const deliver = () => { for (const listener of channel.listeners) listener({ data }); };
      const delay = FakeBroadcastChannel.delayFor(data);
      if (delay > 0) setTimeout(deliver, delay);
      else queueMicrotask(deliver);
    }
  }
}

export function withBrowserGlobals(t, overrides) {
  const previous = new Map();
  for (const [key, value] of Object.entries(overrides)) {
    previous.set(key, Object.getOwnPropertyDescriptor(globalThis, key));
    Object.defineProperty(globalThis, key, { value, writable: true, configurable: true, enumerable: true });
  }
  t.after(() => {
    for (const [key, descriptor] of previous.entries()) {
      if (descriptor) Object.defineProperty(globalThis, key, descriptor);
      else delete globalThis[key];
    }
  });
}
