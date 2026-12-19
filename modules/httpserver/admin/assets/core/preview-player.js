import { vt } from "./view-i18n.js";

let hlsPromise = null;

function loadHls() {
  if (window.Hls) return Promise.resolve(window.Hls);
  if (!hlsPromise) {
    hlsPromise = new Promise((resolve) => {
      const script = document.createElement("script");
      script.src = "/admin/assets/third_party/hls.min.js";
      const fail = () => {
        script.remove();
        resolve(null);
      };
      script.onload = () => window.Hls ? resolve(window.Hls) : fail();
      script.onerror = fail;
      document.head.append(script);
    }).finally(() => {
      hlsPromise = null;
    });
  }
  return hlsPromise;
}

export async function startPreview(video, source, signal, fail) {
  const Hls = await loadHls();
  if (signal.aborted || !video.isConnected) return;
  if (!Hls || !Hls.isSupported()) {
    fail(vt(Hls ? "preview.unsupported" : "preview.loadFailed"));
    return;
  }
  const player = new Hls({
    enableWorker: true,
    lowLatencyMode: true,
    liveMaxUnchangedPlaylistRefresh: 12,
    appendTimeout: 30000,
  });
  let destroyed = false;
  const destroy = () => {
    if (destroyed) return;
    destroyed = true;
    player.destroy();
  };
  signal.addEventListener("abort", destroy, { once: true });
  let recovering = false;
  video.addEventListener("playing", () => { recovering = false; }, { signal });
  player.on(Hls.Events.ERROR, (_event, data) => {
    if (destroyed || !data.fatal) return;
    if (!recovering && data.type === Hls.ErrorTypes.NETWORK_ERROR) {
      recovering = true;
      fail(vt("preview.network", { detail: data.details }));
      player.startLoad();
      return;
    }
    if (!recovering && data.type === Hls.ErrorTypes.MEDIA_ERROR) {
      recovering = true;
      fail(vt("preview.decode", { detail: data.details }));
      player.recoverMediaError();
      return;
    }
    fail(vt("preview.failed", { detail: data.details }));
    destroy();
  });
  try {
    player.loadSource(source);
    player.attachMedia(video);
  } catch (error) {
    destroy();
    throw error;
  }
}
