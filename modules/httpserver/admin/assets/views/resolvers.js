import { h } from "/admin/assets/core/dom.js";
import { endpoints } from "/admin/assets/core/api.js";
import { vt } from "/admin/assets/core/view-i18n.js";
import { badge, button, card, emptyState, field, input, select, setBusy, table } from "/admin/assets/ui/kit.js";
import { closeModal, confirmDialog, openModal, toast, toastError } from "/admin/assets/ui/overlay.js";

export function resolversCard(ctx, data, egressData) {
  const resolvers = data?.resolvers || [];
  const defaultKeyID = data?.default_key_resolver || "";
  const proxies = (egressData?.proxies || []).filter((item) => !item.disabled);

  const keyCapable = resolvers.filter((item) => !item.disabled && item.key_url);
  const defaultChoices = [
    ["", vt("resolver.defaultKeyNone")],
    ...keyCapable.map((item) => [item.id, item.name ? `${item.id} · ${item.name}` : item.id]),
  ];
  if (defaultKeyID && !defaultChoices.some(([val]) => val === defaultKeyID)) {
    defaultChoices.push([defaultKeyID, `${defaultKeyID}`]);
  }
  const defaultSelect = select("default_key_resolver", defaultChoices, defaultKeyID);
  defaultSelect.addEventListener("change", async () => {
    defaultSelect.disabled = true;
    try {
      await endpoints.setDefaultKeyResolver(defaultSelect.value);
      toast(vt("resolver.defaultKeySaved"));
      await ctx.reload();
    } catch (error) {
      toastError(error, vt("resolver.defaultKeyFailed"), { serverDetail: true });
      defaultSelect.value = defaultKeyID;
      defaultSelect.disabled = false;
    }
  });

  const listNode = resolvers.length
    ? table(
        [vt("resolver.id"), vt("resolver.stages"), vt("resolver.proxy"), vt("resolver.timeout"), vt("resolver.status"), ""],
        resolvers.map((item) => resolverRow(ctx, item, defaultKeyID, proxies)),
      )
    : emptyState(
        vt("resolver.empty"),
        vt("resolver.emptyHint"),
        button(vt("resolver.add"), { kind: "primary", iconName: "plus", onClick: () => openResolverEditor(ctx, null, proxies) }),
      );

  return card({
    title: vt("resolver.title"),
    description: vt("resolver.description"),
    action: button(vt("resolver.add"), { size: "small", iconName: "plus", onClick: () => openResolverEditor(ctx, null, proxies) }),
    body: h(
      "div",
      { class: "stack" },
      resolvers.length ? field(vt("resolver.defaultKey"), defaultSelect, vt("resolver.defaultKeyHint")) : null,
      listNode,
    ),
  });
}

function resolverRow(ctx, item, defaultKeyID, proxies) {
  const stages = [];
  if (item.source_url) stages.push(badge(vt("resolver.stageSource"), "info"));
  if (item.key_url) stages.push(badge(vt("resolver.stageKey"), "info"));
  if (defaultKeyID === item.id) stages.push(badge(vt("resolver.defaultBadge"), "success"));

  return h(
    "tr",
    {},
    h(
      "td",
      {},
      h("strong", { class: "mono", text: item.id }),
      item.name ? h("div", { class: "muted", text: item.name }) : null,
    ),
    h("td", {}, h("div", { class: "badge-row" }, ...stages)),
    h("td", { class: "mono muted", text: item.proxy || "direct" }),
    h("td", { class: "mono muted", text: `${item.timeout_ms || 5000} ms` }),
    h("td", {}, item.disabled ? badge(vt("state.disabled"), "neutral") : badge(vt("state.enabled"), "success")),
    h(
      "td",
      {},
      h(
        "div",
        { class: "row-actions" },
        button(vt("resolver.test"), { size: "small", iconName: "activity", onClick: () => openResolverTest(item) }),
        button(vt("resolver.edit"), { size: "small", onClick: () => openResolverEditor(ctx, item, proxies) }),
        button(vt("common.delete"), { kind: "danger", size: "small", onClick: () => removeResolver(ctx, item) }),
      ),
    ),
  );
}

function parseHeaders(text) {
  const out = {};
  for (const line of String(text || "").split("\n")) {
    const idx = line.indexOf(":");
    if (idx > 0) {
      out[line.slice(0, idx).trim()] = line.slice(idx + 1).trim();
    }
  }
  return out;
}

function openResolverEditor(ctx, existing, proxies) {
  const idInput = input("resolver_id", existing?.id || "", {
    required: true,
    disabled: Boolean(existing),
    placeholder: "edge-auth",
    maxlength: 64,
  });
  const nameInput = input("resolver_name", existing?.name || "", { placeholder: vt("resolver.namePlaceholder") });
  const sourceInput = input("resolver_source_url", existing?.source_url || "", {
    type: "url",
    placeholder: "https://resolver.example.com/v1/source",
  });
  const keyInput = input("resolver_key_url", existing?.key_url || "", {
    type: "url",
    placeholder: "https://resolver.example.com/v1/keys",
  });
  const proxyChoices = [
    ["auto", vt("resolver.proxyAuto")],
    ["direct", vt("resolver.proxyDirect")],
    ...proxies.map((p) => [p.id, p.name ? `${p.id} · ${p.name}` : p.id]),
  ];
  if (existing?.proxy && !proxyChoices.some(([val]) => val === existing.proxy)) {
    proxyChoices.push([existing.proxy, existing.proxy]);
  }
  const proxySelect = select("resolver_proxy", proxyChoices, existing?.proxy || "direct");
  const timeoutInput = input("resolver_timeout_ms", String(existing?.timeout_ms || 5000), {
    type: "number",
    min: 100,
    max: 60000,
  });
  const headersInput = h("textarea", {
    name: "resolver_headers",
    rows: 3,
    placeholder: "Authorization: Bearer …",
  });
  headersInput.value = Object.entries(existing?.headers || {}).map(([k, v]) => `${k}: ${v}`).join("\n");
  const disabledInput = h("input", { type: "checkbox", checked: Boolean(existing?.disabled) });

  const buildProfile = () => ({
    id: existing ? existing.id : idInput.value.trim(),
    name: nameInput.value.trim(),
    source_url: sourceInput.value.trim(),
    key_url: keyInput.value.trim(),
    proxy: proxySelect.value,
    timeout_ms: Number(timeoutInput.value || 5000),
    headers: parseHeaders(headersInput.value),
    disabled: disabledInput.checked,
  });

  const saveBtn = button(vt(existing ? "channel.save" : "resolver.add"), {
    kind: "primary",
    iconName: "check",
    onClick: async () => {
      const body = buildProfile();
      if (!body.id || (!body.source_url && !body.key_url)) {
        if (!body.id) idInput.setAttribute("aria-invalid", "true");
        toast(vt("resolver.required"), vt("resolver.requiredHint"), "danger");
        return;
      }
      setBusy(saveBtn, true);
      try {
        if (existing) await endpoints.updateResolver(existing.id, body, existing.revision);
        else await endpoints.createResolver(body);
        closeModal();
        toast(vt(existing ? "resolver.saved" : "resolver.created"));
        await ctx.reload();
      } catch (error) {
        toastError(error, vt("resolver.saveFailed"), { serverDetail: true });
        setBusy(saveBtn, false);
      }
    },
  });

  openModal({
    title: existing ? vt("resolver.editTitle", { id: existing.id }) : vt("resolver.createTitle"),
    description: vt(existing ? "resolver.editDescription" : "resolver.createDescription"),
    body: h(
      "div",
      { class: "stack" },
      h(
        "div",
        { class: "form-grid" },
        field(vt("resolver.id"), idInput, vt(existing ? "resolver.idEditHint" : "resolver.idHint")),
        field(vt("resolver.name"), nameInput),
      ),
      field(vt("resolver.sourceURL"), sourceInput, vt("resolver.sourceURLHint")),
      field(vt("resolver.keyURL"), keyInput, vt("resolver.keyURLHint")),
      h(
        "div",
        { class: "form-grid" },
        field(vt("resolver.proxy"), proxySelect),
        field(vt("resolver.timeoutField"), timeoutInput, vt("resolver.timeoutHint")),
      ),
      field(vt("resolver.headers"), headersInput, vt("resolver.headersHint")),
      existing ? h("label", { class: "check-row" }, disabledInput, h("span", { text: vt("resolver.disabled") })) : null,
    ),
    actions: [button(vt("common.cancel"), { onClick: closeModal }), saveBtn],
  });
}

function openResolverTest(item) {
  const sampleURL = input("test_source_url", "https://example.com/live/manifest.mpd", { type: "url" });
  const sampleKIDs = input("test_kids", "", { placeholder: "00112233445566778899aabbccddeeff" });
  const runBtn = button(vt("resolver.testRun"), {
    kind: "primary",
    iconName: "activity",
    onClick: async () => {
      setBusy(runBtn, true);
      try {
        const kids = sampleKIDs.value.split(",").map((s) => s.trim()).filter(Boolean);
        const res = await endpoints.testResolver({
          profile: item,
          test_source_url: sampleURL.value.trim(),
          test_kids: kids,
        });
        if (!res.source_tested && !res.key_tested) {
          toast(vt("resolver.testNothing"), vt("resolver.testNothingHint"), "info");
          return;
        }
        toast(
          vt("resolver.testOK"),
          vt("resolver.testOKDetail", {
            duration: res.dur_ms,
            source: res.source_tested ? vt("resolver.testPassed") : vt("resolver.testSkipped"),
            keys: res.key_tested ? vt("resolver.testKeysCount", { count: res.keys_resolved }) : vt("resolver.testSkipped"),
          }),
        );
        closeModal();
      } catch (error) {
        toastError(error, vt("resolver.testFailed"), { serverDetail: true });
      } finally {
        setBusy(runBtn, false);
      }
    },
  });

  openModal({
    title: vt("resolver.testTitle", { id: item.id }),
    description: vt("resolver.testDescription"),
    body: h(
      "div",
      { class: "stack" },
      field(vt("resolver.testSourceURL"), sampleURL),
      item.key_url ? field(vt("resolver.testKIDs"), sampleKIDs, vt("resolver.testKIDsHint")) : null,
    ),
    actions: [button(vt("common.cancel"), { onClick: closeModal }), runBtn],
  });
}

async function removeResolver(ctx, item) {
  const accepted = await confirmDialog({
    title: vt("resolver.deleteTitle", { id: item.id }),
    description: vt("resolver.deleteDescription"),
    warning: vt("resolver.deleteWarning"),
    confirmLabel: vt("common.delete"),
  });
  if (!accepted) return;
  try {
    await endpoints.deleteResolver(item.id, item.revision);
    toast(vt("resolver.deleted"));
    await ctx.reload();
  } catch (error) {
    toastError(error, vt("resolver.deleteFailed"), { serverDetail: true });
  }
}
