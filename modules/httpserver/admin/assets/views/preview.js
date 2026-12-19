import { h } from "/admin/assets/core/dom.js";
import { endpoints } from "/admin/assets/core/api.js";
import { startPreview } from "/admin/assets/core/preview-player.js";
import { viewLocale, vt } from "/admin/assets/core/view-i18n.js";
import { button } from "/admin/assets/ui/kit.js";
import { closeModal, openModal, toastError } from "/admin/assets/ui/overlay.js";

let previewRequest = 0;

function sameOrigin(playURL) {
  try {
    const parsed = new URL(playURL, window.location.href);
    return parsed.pathname + parsed.search;
  } catch {
    return playURL;
  }
}

export async function previewChannel(channel) {
  const request = ++previewRequest;
  const controller = new AbortController();
  const { signal } = controller;
  try {
    const preview = await endpoints.previewChannel(channel.id);
    if (request !== previewRequest) return;
    const source = sameOrigin(preview.play_url);
    const video = h("video", { class: "player", controls: true, autoplay: true, playsinline: true });
    const status = h("p", { class: "muted", text: vt("preview.connecting") });
    const expiry = new Date(preview.expires_at).toLocaleTimeString(viewLocale(), { hour: "2-digit", minute: "2-digit" });

    openModal({
      title: channel.title || channel.id,
      description: vt("preview.description", { time: expiry }),
      body: h("div", {}, video, status),
      actions: [button(vt("common.close"), { onClick: closeModal })],
      onClose: () => {
        controller.abort();
        video.removeAttribute("src");
        video.load();
      },
    });

    const fail = (message) => {
      status.textContent = message;
      status.classList.add("is-error");
    };
    video.addEventListener("playing", () => {
      status.textContent = "";
      status.classList.remove("is-error");
    }, { signal });

    if (video.canPlayType("application/vnd.apple.mpegurl")) {
      video.addEventListener("error", () => {
        fail(vt("preview.failed", { detail: video.error?.message || vt("preview.browserRejected") }));
      }, { signal });
      video.src = source;
      return;
    }

    await startPreview(video, source, signal, fail);
  } catch (error) {
    if (signal.aborted || request !== previewRequest) return;
    toastError(error, vt("preview.openFailed"));
  }
}
