import { endpoints, hasSession, isAbort } from "./api.js";
import { vt } from "./view-i18n.js";

const POLL_INTERVAL_MS = 1000;

export const store = {
  me: null,
  version: "",
  status: null,
  online: false,
  lastSyncAt: 0,
  channels: [],
  upstreams: [],
};

const listeners = new Set();
const sessionsByChannel = new Map();
const upstreamsByID = new Map();
let indexedSessionsRef = null;
let indexedUpstreamsRef = null;
let timer = null;
let inFlight = null;
let catalogPromise = null;
let catalogLoaded = false;

function syncSessionIndex() {
  const sessions = store.status?.sessions || null;
  if (sessions === indexedSessionsRef) return;
  indexedSessionsRef = sessions;
  sessionsByChannel.clear();
  if (!sessions) return;
  for (let i = 0; i < sessions.length; i += 1) {
    const item = sessions[i];
    if (item && !sessionsByChannel.has(item.channel_id)) {
      sessionsByChannel.set(item.channel_id, item);
    }
  }
}

function syncUpstreamIndex() {
  const upstreams = store.upstreams;
  if (upstreams === indexedUpstreamsRef) return;
  indexedUpstreamsRef = upstreams;
  upstreamsByID.clear();
  if (!upstreams) return;
  for (let i = 0; i < upstreams.length; i += 1) {
    const item = upstreams[i];
    if (item && !upstreamsByID.has(item.id)) {
      upstreamsByID.set(item.id, item.base_url || "");
    }
  }
}

export function subscribe(listener) {
  listeners.add(listener);
  return () => listeners.delete(listener);
}

function emit() {
  for (const listener of listeners) listener(store);
}

export function sessionFor(channelID) {
  syncSessionIndex();
  return sessionsByChannel.get(channelID) || null;
}

export function upstreamBase(id) {
  syncUpstreamIndex();
  return upstreamsByID.get(id) || "";
}

export function sourceURL(upstreamID, path, directURL = "") {
  if (directURL?.trim()) return directURL.trim();
  const base = upstreamBase(upstreamID);
  if (!base) return path || vt("channels.noSource");
  return `${base.replace(/\/+$/, "")}/${String(path || "").replace(/^\/+/, "")}`;
}

export async function refreshStatus() {
  if (!hasSession() || inFlight) return;
  inFlight = endpoints.status();
  try {
    store.status = await inFlight;
    syncSessionIndex();
    store.online = true;
    store.lastSyncAt = Date.now();
  } catch (error) {
    if (isAbort(error)) return;
    store.online = false;
  } finally {
    inFlight = null;
    emit();
  }
}

function schedule() {
  clearTimeout(timer);
  if (!hasSession() || (typeof document !== "undefined" && document.hidden)) return;
  timer = setTimeout(async () => {
    await refreshStatus();
    schedule();
  }, POLL_INTERVAL_MS);
}

export function startPolling() {
  stopPolling();
  refreshStatus().then(schedule);
}

export function stopPolling() {
  clearTimeout(timer);
  timer = null;
}

if (typeof document !== "undefined") {
  document.addEventListener("visibilitychange", () => {
    if (document.hidden) stopPolling();
    else if (hasSession()) startPolling();
  });
}

export async function loadCatalog({ force = false, signal } = {}) {
  if (!force && catalogLoaded) return store;
  if (!force && catalogPromise) return catalogPromise;

  catalogPromise = (async () => {
    const [channels, upstreams] = await Promise.all([endpoints.channels(signal), endpoints.upstreams(signal)]);
    store.channels = [...(channels.channels || [])].sort((a, b) => (a.sort_order || 0) - (b.sort_order || 0));
    store.upstreams = upstreams.upstreams || [];
    syncUpstreamIndex();
    catalogLoaded = true;
    emit();
    return store;
  })();

  try {
    return await catalogPromise;
  } finally {
    catalogPromise = null;
  }
}

export function invalidateCatalog() {
  catalogLoaded = false;
  store.channels = [];
  store.upstreams = [];
  syncUpstreamIndex();
}

export function resetStore() {
  stopPolling();
  store.me = null;
  store.status = null;
  store.online = false;
  store.channels = [];
  store.upstreams = [];
  syncSessionIndex();
  syncUpstreamIndex();
  catalogLoaded = false;
  emit();
}
