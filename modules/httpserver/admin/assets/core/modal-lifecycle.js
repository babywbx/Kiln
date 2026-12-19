export function modalLifecycle() {
  let active = null;

  function finish() {
    if (!active) return;
    const { dialog, cleanup } = active;
    active = null;
    dialog.removeEventListener("close", onClose);
    cleanup();
  }

  function onClose(event) {
    if (!event.currentTarget.open) finish();
  }

  return {
    replace(dialog, cleanup) {
      finish();
      active = { dialog, cleanup };
      dialog.addEventListener("close", onClose);
    },
    close() {
      active?.dialog.close();
      finish();
    },
  };
}
