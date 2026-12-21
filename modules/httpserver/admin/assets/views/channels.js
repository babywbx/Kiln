import { frag, h, icon } from "/admin/assets/core/dom.js";
import { endpoints } from "/admin/assets/core/api.js";
import { invalidateCatalog, loadCatalog, refreshStatus, sessionFor, sourceURL, store } from "/admin/assets/core/store.js";
import { vt } from "/admin/assets/core/view-i18n.js";
import { badge, button, card, channelCell, emptyState, field, iconButton, input, linkButton, notice, pageHead, runModeLabel, select, setBusy, stateBadge } from "/admin/assets/ui/kit.js";
import { closeModal, confirmDialog, openModal, toast, toastError } from "/admin/assets/ui/overlay.js";
import { matchBadge, matchMap } from "/admin/assets/views/epg.js";
import { previewChannel } from "/admin/assets/views/preview.js";
import { buildSearchIndex, searchIndex, searchIndexSync } from "/admin/assets/core/search.js";

export function matchesQuery(channel, query) {
  if (!query) return true;
  const needle = query.trim().toLowerCase();
  if (!needle) return true;
  return `${channel.title} ${channel.id} ${channel.group || ""}`.toLowerCase().includes(needle);
}

export async function renderChannels(ctx) {
  const [, matchData] = await Promise.all([
    loadCatalog({ force: true, signal: ctx.signal }),
    endpoints.epgMatches(ctx.signal),
    refreshStatus(),
  ]);
  if (!ctx.alive()) return frag();

  const matches = matchMap(matchData.matches);
  const epgCell = (channel) =>
    channel.disabled ? h("span", { class: "muted", text: "—" }) : matchBadge(matches.get(channel.id)?.status);
  let query = "";
  let selectedGroup = "";
  let matched = null;
  let searchable = null;
  let searchDocs = null;
  let romanizeToken = 0;
  const filter = input("filter", "", { placeholder: vt("channels.filter"), type: "search" });
  filter.setAttribute("aria-label", vt("channels.filterAria"));

  const distinctGroups = [...new Set(store.channels.map((ch) => (ch.group || "").trim()).filter(Boolean))].sort((a, b) => a.localeCompare(b));
  const hasUngrouped = store.channels.some((ch) => !(ch.group || "").trim());
  const groupChoices = [
    ["", vt("channels.groupAll")],
    ...distinctGroups.map((g) => [`group:${g}`, g]),
    ...(distinctGroups.length && hasUngrouped ? [["__ungrouped__", vt("channels.groupUngrouped")]] : []),
  ];
  const groupSelect = select("group_filter", groupChoices, "");
  groupSelect.setAttribute("aria-label", vt("channels.groupAria"));
  const matchesGroup = (channel) => {
    if (!selectedGroup) return true;
    const g = (channel.group || "").trim();
    if (selectedGroup === "__ungrouped__") return g === "";
    return `group:${g}` === selectedGroup;
  };

  const count = h("span", { class: "muted", text: "" });
  const tbody = h("tbody");
  const cards = h("div", { class: "record-list" });
  const mobileMedia = matchMedia("(max-width: 680px)");

  const move = async (id, delta) => {
    const ids = store.channels.map((channel) => channel.id);
    const from = ids.indexOf(id);
    const to = from + delta;
    if (from < 0 || to < 0 || to >= ids.length) return;
    [ids[from], ids[to]] = [ids[to], ids[from]];
    try {
      const revisions = Object.fromEntries(store.channels.map((channel) => [channel.id, channel.revision]));
      await endpoints.reorderChannels(ids, revisions);
      invalidateCatalog();
      toast(vt("channels.reordered"));
      await ctx.reload();
    } catch (error) {
      toastError(error, vt("channels.reorderFailed"));
    }
  };

  const stateOf = (channel) => {
    if (channel.disabled) return "disabled";
    const session = sessionFor(channel.id);
    return session ? session.state || "unknown" : "idle";
  };

  const toggleSession = async (channel, control) => {
    const active = Boolean(sessionFor(channel.id));
    if (active) {
      const accepted = await confirmDialog({
        title: vt("channel.stopTitle"),
        description: vt("channel.stopDesc", { id: channel.id }),
        warning: vt("channel.stopWarning"),
        confirmLabel: vt("channel.stopAction"),
      });
      if (!accepted) return;
    }
    const restoreFocus = document.activeElement === control;
    if (restoreFocus) control.dataset.restoreFocus = "true";
    setBusy(control, true);
    try {
      if (active) await endpoints.stopSession(channel.id);
      else await endpoints.warmupChannel(channel.id);
      await refreshStatus();
      if (active) toast(vt("channel.stopped"));
      else toast(vt("channel.starting"), vt("channel.startingHint"));
    } catch (error) {
      toastError(error, vt(active ? "channel.stopFailed" : "channel.startFailed"));
    } finally {
      setBusy(control, false);
      delete control.dataset.restoreFocus;
      if (restoreFocus && control.isConnected) control.focus();
    }
  };

  const rowToggle = (channel) => {
    const active = Boolean(sessionFor(channel.id));
    return iconButton(active ? "square" : "play", vt(active ? "channels.stopNamed" : "channels.startNamed", { name: channel.title || channel.id }), {
      variant: "outline",
      kind: active ? "danger" : "",
      disabled: channel.disabled,
      onClick: (event) => toggleSession(channel, event.currentTarget),
    });
  };

  const cardToggle = (channel) => {
    const active = Boolean(sessionFor(channel.id));
    return button(vt(active ? "channel.stopAction" : "channel.start"), {
      iconName: active ? "square" : "play",
      kind: active ? "danger" : "secondary",
      disabled: channel.disabled,
      onClick: (event) => toggleSession(channel, event.currentTarget),
    });
  };

  const previewCell = (channel) => {
    const label = vt("channels.previewNamed", { name: channel.title || channel.id });
    return h(
      "button",
      { class: "cell-link", type: "button", title: label, "aria-label": label, disabled: channel.disabled, onClick: () => previewChannel(channel) },
      channelCell(channel),
    );
  };

  const swap = (control, next) => {
    const restoreFocus = document.activeElement === control || control.dataset.restoreFocus === "true";
    control.replaceWith(next);
    if (restoreFocus) next.focus();
    return next;
  };

  const entries = store.channels.map((channel, index) => ({
    channel,
    index,
    state: "",
    tr: null,
    slot: null,
    up: null,
    down: null,
    toggle: null,
    card: null,
    cardSlot: null,
    cardToggle: null,
  }));

  const buildRow = (entry) => {
    const { channel } = entry;
    const route = `/admin/channels/${encodeURIComponent(channel.id)}`;
    entry.state = stateOf(channel);
    entry.slot = h("span", { class: "state-slot" }, stateBadge(channel, sessionFor(channel.id)));
    entry.up = iconButton("arrow-up", vt("channels.moveUp", { name: channel.title }), { variant: "outline", onClick: () => move(channel.id, -1) });
    entry.down = iconButton("arrow-down", vt("channels.moveDown", { name: channel.title }), { variant: "outline", onClick: () => move(channel.id, 1) });
    entry.toggle = rowToggle(channel);
    entry.tr = h(
      "tr",
      {},
      h("td", {}, previewCell(channel)),
      h(
        "td",
        {},
        h(
          "div",
          { class: "source-cell" },
          h("span", { class: "mono truncate", text: sourceURL(channel.upstream, channel.path, channel.source_url) }),
          h("small", { text: channel.source_url ? vt("channels.fullSource") : channel.upstream ? vt("channels.upstream", { id: channel.upstream }) : vt("channels.noSource") }),
        ),
      ),
      h("td", {}, badge((channel.ingress || "—").toUpperCase(), "neutral")),
      h("td", { class: "muted", text: runModeLabel(channel) }),
      h("td", {}, epgCell(channel)),
      h("td", {}, entry.slot),
      h(
        "td",
        {},
        h(
          "div",
          { class: "row-actions" },
          entry.toggle,
          entry.up,
          entry.down,
          linkButton(vt("channels.configure"), route, { iconName: "sliders-horizontal" }),
        ),
      ),
    );
  };

  const buildCard = (entry) => {
    const { channel } = entry;
    const route = `/admin/channels/${encodeURIComponent(channel.id)}`;
    entry.state = stateOf(channel);
    entry.cardSlot = h("span", { class: "state-slot" }, stateBadge(channel, sessionFor(channel.id)));
    entry.cardToggle = cardToggle(channel);
    entry.card = h(
      "article",
      { class: "record" },
      h("div", { class: "record-head" }, previewCell(channel), entry.cardSlot),
      h("div", { class: "record-source mono truncate", text: sourceURL(channel.upstream, channel.path, channel.source_url) }),
      h(
        "div",
        { class: "record-meta" },
        h("span", {}, h("small", { text: vt("channels.format") }), h("span", { text: (channel.ingress || "—").toUpperCase() })),
        h("span", {}, h("small", { text: vt("channels.runMode") }), h("span", { text: runModeLabel(channel) })),
        h("span", {}, h("small", { text: vt("channels.epg") }), epgCell(channel)),
      ),
      h(
        "div",
        { class: "record-actions" },
        linkButton(vt("channels.configureChannel"), route, { kind: "primary", iconName: "sliders-horizontal" }),
        entry.cardToggle,
      ),
    );
  };

  const emptyCell = h("td", { colspan: 7 });
  const emptyRow = h("tr", { hidden: true }, emptyCell);
  const emptyCard = h("div", { hidden: true });
  let emptyKind = "";

  const clearFilter = () => {
    filter.value = "";
    groupSelect.value = "";
    query = "";
    selectedGroup = "";
    matched = null;
    romanizeToken += 1;
    applyFilter();
  };

  const makeEmpty = () =>
    (query || selectedGroup)
      ? emptyState(vt("channels.noMatch"), vt("channels.noMatchHint"), button(vt("channels.clearFilter"), { onClick: clearFilter }))
      : emptyState(vt("channels.empty"), vt("channels.emptyHint"), linkButton(vt("channels.add"), "/admin/channels?new=1", { kind: "primary", iconName: "plus" }));

  const buildTable = () => {
    const batch = frag();
    for (const entry of entries) {
      buildRow(entry);
      batch.append(entry.tr);
    }
    batch.append(emptyRow);
    tbody.append(batch);
  };

  const buildCards = () => {
    const batch = frag();
    for (const entry of entries) {
      buildCard(entry);
      batch.append(entry.card);
    }
    batch.append(emptyCard);
    cards.append(batch);
  };

  const applyFilter = () => {
    if (mobileMedia.matches) {
      if (!cards.childElementCount) buildCards();
    } else if (!tbody.childElementCount) {
      buildTable();
    }

    const locked = Boolean(query.trim() || selectedGroup);
    let shown = 0;
    for (const entry of entries) {
      const textMatch = matched ? matched.has(entry.channel.id) : matchesQuery(entry.channel, query);
      const visible = textMatch && matchesGroup(entry.channel);
      if (visible) shown += 1;
      if (entry.tr) entry.tr.hidden = !visible;
      if (entry.card) entry.card.hidden = !visible;
      if (entry.up) entry.up.disabled = locked || entry.index === 0;
      if (entry.down) entry.down.disabled = locked || entry.index === entries.length - 1;
    }

    count.textContent = (query || selectedGroup) ? vt("channels.countFiltered", { shown, total: entries.length }) : vt("common.channels", { count: entries.length });

    const kind = (query || selectedGroup) ? "filtered" : "blank";
    if (!shown && emptyKind !== kind) {
      emptyKind = kind;
      emptyCell.replaceChildren(makeEmpty());
      emptyCard.replaceChildren(makeEmpty());
    }
    emptyRow.hidden = Boolean(shown);
    emptyCard.hidden = Boolean(shown);
  };

  const repaintStates = () => {
    if (!ctx.alive()) return;
    for (const entry of entries) {
      const state = stateOf(entry.channel);
      if (state === entry.state) continue;
      entry.state = state;
      const session = sessionFor(entry.channel.id);
      entry.slot?.replaceChildren(stateBadge(entry.channel, session));
      entry.cardSlot?.replaceChildren(stateBadge(entry.channel, session));
      if (entry.toggle) entry.toggle = swap(entry.toggle, rowToggle(entry.channel));
      if (entry.cardToggle) entry.cardToggle = swap(entry.cardToggle, cardToggle(entry.channel));
    }
  };

  const romanizeFilter = async () => {
    const raw = query;
    const token = (romanizeToken += 1);
    if (!raw.trim()) return;
    try {
      searchable ??= buildSearchIndex(entries.map((entry) => entry.channel)).then((docs) => {
        searchDocs = docs;
        return docs;
      });
      const results = await searchIndex(await searchable, raw, entries.length);
      if (token !== romanizeToken) return;
      matched = new Set(results.map((item) => item.id));
      applyFilter();
    } catch {
      matched = null;
    }
  };

  filter.addEventListener("input", () => {
    query = filter.value;
    romanizeToken += 1;
    if (!query.trim()) {
      matched = null;
      applyFilter();
      return;
    }
    if (searchDocs) {
      const results = searchIndexSync(searchDocs, query, entries.length);
      matched = new Set(results.map((item) => item.id));
      applyFilter();
      return;
    }
    matched = null;
    applyFilter();
    romanizeFilter();
  });

  groupSelect.addEventListener("change", () => {
    selectedGroup = groupSelect.value;
    applyFilter();
  });

  const onLayoutChange = () => applyFilter();
  mobileMedia.addEventListener("change", onLayoutChange);
  ctx.onDispose(() => mobileMedia.removeEventListener("change", onLayoutChange));

  applyFilter();
  ctx.watchStatus(repaintStates);

  const downloadPlaylistBlob = (content) => {
    const url = URL.createObjectURL(new Blob([content], { type: "application/vnd.apple.mpegurl" }));
    const anchor = h("a", { href: url, download: "kiln-playlist.m3u" });
    anchor.click();
    setTimeout(() => URL.revokeObjectURL(url), 0);
  };

  const openExportModal = () => {
    const enabledChannels = store.channels.filter((ch) => !ch.disabled);
    if (!enabledChannels.length) {
      toast(vt("export.emptySelection"), vt("export.emptySelectionHint"), "danger");
      return;
    }
    const enabledGroups = [...new Set(enabledChannels.map((ch) => (ch.group || "").trim()))].sort((a, b) => a.localeCompare(b));
    const initialGroup = selectedGroup === "__ungrouped__"
      ? ""
      : selectedGroup.startsWith("group:") ? selectedGroup.slice(6) : (enabledGroups[0] ?? "");
    const initialScope = selectedGroup && enabledGroups.includes(initialGroup) ? "group" : "all";

    const scopeChoices = [
      ["all", vt("export.scopeAll", { count: enabledChannels.length })],
      ...(enabledGroups.length > 1 || (enabledGroups.length === 1 && enabledGroups[0] !== "")
        ? [["group", vt("export.scopeGroup")]]
        : []),
      ["selected", vt("export.scopeSelected")],
    ];
    const scopeSelect = select("export_scope", scopeChoices, scopeChoices.some(([v]) => v === initialScope) ? initialScope : "all");
    const exportGroupSelect = select(
      "export_group",
      enabledGroups.map((g) => [g, g || vt("channels.groupUngrouped")]),
      enabledGroups.includes(initialGroup) ? initialGroup : (enabledGroups[0] ?? ""),
    );
    const groupField = field(vt("export.groupLabel"), exportGroupSelect);

    const checks = new Map();
    const selectedSummary = h("small", { class: "muted", text: "" });
    const updateCount = () => {
      let n = 0;
      for (const box of checks.values()) {
        if (box.checked) n += 1;
      }
      selectedSummary.textContent = vt("export.selectedCount", { count: n });
    };
    const channelRows = enabledChannels.map((ch) => {
      const box = h("input", { type: "checkbox", checked: matchesGroup(ch) });
      box.addEventListener("change", updateCount);
      checks.set(ch.id, box);
      return h(
        "label",
        { class: "check-row" },
        box,
        h(
          "span",
          {},
          h("strong", { text: ch.title || ch.id }),
          h("small", { class: "mono muted", text: ch.group ? `${ch.id} · ${ch.group}` : ch.id }),
        ),
      );
    });
    updateCount();

    const setAllChecks = (checked) => {
      for (const box of checks.values()) box.checked = checked;
      updateCount();
    };
    const pickerPanel = h(
      "div",
      { class: "stack" },
      h(
        "div",
        { class: "inline-row" },
        h("strong", { text: vt("export.channelsLabel") }),
        selectedSummary,
        button(vt("export.selectAll"), { size: "small", onClick: () => setAllChecks(true) }),
        button(vt("export.clearAll"), { size: "small", onClick: () => setAllChecks(false) }),
      ),
      h("div", { class: "check-list" }, ...channelRows),
    );

    const securityNotice = notice("", "info", "shield-check");
    const syncExportMode = () => {
      groupField.hidden = scopeSelect.value !== "group";
      pickerPanel.hidden = scopeSelect.value !== "selected";
      securityNotice.lastElementChild.textContent = vt(scopeSelect.value === "all" ? "export.securityNoticeAll" : "export.securityNotice");
    };
    scopeSelect.addEventListener("change", syncExportMode);
    syncExportMode();

    const downloadBtn = button(vt("export.download"), {
      kind: "primary",
      iconName: "download",
      onClick: async () => {
        let payload = {};
        if (scopeSelect.value === "group") {
          payload = { group: exportGroupSelect.value };
        } else if (scopeSelect.value === "selected") {
          const ids = [...checks.entries()].filter(([, box]) => box.checked).map(([id]) => id);
          if (!ids.length) {
            toast(vt("export.emptySelection"), vt("export.emptySelectionHint"), "danger");
            return;
          }
          payload = { channel_ids: ids };
        }
        setBusy(downloadBtn, true);
        try {
          const content = await endpoints.exportM3U(payload);
          downloadPlaylistBlob(content);
          closeModal();
          toast(vt("channels.exportedM3U"), vt("channels.exportedM3UHint"));
        } catch (error) {
          toastError(error, vt("channels.exportFailed"), { serverDetail: true });
          setBusy(downloadBtn, false);
        }
      },
    });

    openModal({
      title: vt("export.title"),
      description: vt("export.description"),
      body: h(
        "div",
        { class: "stack" },
        field(vt("export.scope"), scopeSelect),
        groupField,
        pickerPanel,
        securityNotice,
      ),
      actions: [button(vt("common.cancel"), { onClick: closeModal }), downloadBtn],
    });
  };

  const openRunModeModal = () => {
    if (!store.channels.length) return;
    const allGroups = [...new Set(store.channels.map((ch) => (ch.group || "").trim()))].sort((a, b) => a.localeCompare(b));
    const initialGroup = selectedGroup === "__ungrouped__"
      ? ""
      : selectedGroup.startsWith("group:") ? selectedGroup.slice(6) : (allGroups[0] ?? "");
    const hasFilter = Boolean(query.trim() || selectedGroup);
    const initialScope = selectedGroup && allGroups.includes(initialGroup) && !query.trim()
      ? "group"
      : hasFilter ? "selected" : "all";

    const modeSelect = select("run_mode_target", [
      ["ondemand", vt("run.ondemand")],
      ["persistent", vt("run.persistent")],
      ["prewarm", vt("run.prewarm")],
    ], "ondemand");
    const modeHint = h("p", { class: "field-hint", text: vt("runMode.hintOndemand") });
    const modeHints = {
      ondemand: "runMode.hintOndemand",
      persistent: "runMode.hintPersistent",
      prewarm: "runMode.hintPrewarm",
    };
    modeSelect.addEventListener("change", () => {
      modeHint.textContent = vt(modeHints[modeSelect.value] || "runMode.hintOndemand");
    });

    const scopeChoices = [
      ["all", vt("runMode.scopeAll", { count: store.channels.length })],
      ...(allGroups.length > 1 || (allGroups.length === 1 && allGroups[0] !== "")
        ? [["group", vt("runMode.scopeGroup")]]
        : []),
      ["selected", vt("runMode.scopeSelected")],
    ];
    const scopeSelect = select("run_mode_scope", scopeChoices, scopeChoices.some(([v]) => v === initialScope) ? initialScope : "all");
    const targetGroupSelect = select(
      "run_mode_group",
      allGroups.map((g) => [g, g || vt("channels.groupUngrouped")]),
      allGroups.includes(initialGroup) ? initialGroup : (allGroups[0] ?? ""),
    );
    const groupField = field(vt("runMode.groupLabel"), targetGroupSelect);

    const checks = new Map();
    const selectedSummary = h("small", { class: "muted", text: "" });
    const updateCount = () => {
      let n = 0;
      for (const box of checks.values()) {
        if (box.checked) n += 1;
      }
      selectedSummary.textContent = vt("runMode.selectedCount", { count: n });
    };
    const isCurrentlyVisible = (ch) => {
      const textMatch = matched ? matched.has(ch.id) : matchesQuery(ch, query);
      return textMatch && matchesGroup(ch);
    };
    const channelRows = store.channels.map((ch) => {
      const box = h("input", { type: "checkbox", checked: isCurrentlyVisible(ch) });
      box.addEventListener("change", updateCount);
      checks.set(ch.id, box);
      return h(
        "label",
        { class: "check-row" },
        box,
        h(
          "span",
          {},
          h("strong", { text: ch.title || ch.id }),
          h("small", { class: "mono muted", text: `${ch.id}${ch.group ? ` · ${ch.group}` : ""} · ${runModeLabel(ch)}` }),
        ),
      );
    });
    updateCount();

    const setAllChecks = (checked) => {
      for (const box of checks.values()) box.checked = checked;
      updateCount();
    };
    const pickerPanel = h(
      "div",
      { class: "stack" },
      h(
        "div",
        { class: "inline-row" },
        h("strong", { text: vt("runMode.channelsLabel") }),
        selectedSummary,
        button(vt("export.selectAll"), { size: "small", onClick: () => setAllChecks(true) }),
        button(vt("export.clearAll"), { size: "small", onClick: () => setAllChecks(false) }),
      ),
      h("div", { class: "check-list" }, ...channelRows),
    );

    const syncScope = () => {
      groupField.hidden = scopeSelect.value !== "group";
      pickerPanel.hidden = scopeSelect.value !== "selected";
    };
    scopeSelect.addEventListener("change", syncScope);
    syncScope();

    const applyBtn = button(vt("runMode.apply"), {
      kind: "primary",
      iconName: "check",
      onClick: async () => {
        const payload = { mode: modeSelect.value };
        if (scopeSelect.value === "group") {
          payload.group = targetGroupSelect.value;
        } else if (scopeSelect.value === "selected") {
          const ids = [...checks.entries()].filter(([, box]) => box.checked).map(([id]) => id);
          if (!ids.length) {
            toast(vt("runMode.emptySelection"), vt("runMode.emptySelectionHint"), "danger");
            return;
          }
          payload.channel_ids = ids;
        }
        setBusy(applyBtn, true);
        try {
          const res = await endpoints.setChannelsRunMode(payload);
          closeModal();
          invalidateCatalog();
          toast(vt("runMode.updated"), vt("channels.changed", { count: res.changed || 0 }));
          await ctx.reload();
        } catch (error) {
          toastError(error, vt("runMode.failed"));
          setBusy(applyBtn, false);
        }
      },
    });

    openModal({
      title: vt("runMode.title"),
      description: vt("runMode.description"),
      body: h(
        "div",
        { class: "stack" },
        h("div", {}, field(vt("runMode.target"), modeSelect), modeHint),
        field(vt("runMode.scope"), scopeSelect),
        groupField,
        pickerPanel,
      ),
      actions: [button(vt("common.cancel"), { onClick: closeModal }), applyBtn],
    });
  };

  return frag(
    pageHead(vt("channels.title"), vt("channels.description"), [
      button(vt("channels.bulkRunMode"), { iconName: "sliders-horizontal", disabled: !store.channels.length, onClick: openRunModeModal }),
      button(vt("channels.enableAll"), { iconName: "power", disabled: !store.channels.length, onClick: () => setAll(ctx, false) }),
      button(vt("channels.disableAll"), { iconName: "ban", disabled: !store.channels.length, onClick: () => setAll(ctx, true) }),
      button(vt("channels.importM3U"), { iconName: "upload", onClick: () => openImportModal(ctx) }),
      button(vt("channels.exportM3U"), { iconName: "download", disabled: !store.channels.length, onClick: openExportModal }),
      linkButton(vt("channels.add"), "/admin/channels?new=1", { kind: "primary", iconName: "plus" }),
    ]),
    h("div", { class: "toolbar" }, h("div", { class: "search-field" }, icon("search", 18), filter), distinctGroups.length ? groupSelect : null, count),
    card({
      body: frag(h("div", { class: "desktop-only" }, h("div", { class: "table-wrap" }, h("table", {}, h("thead", {}, h("tr", {}, ["channel", "source", "format", "runMode", "epg", "status", ""].map((key) => h("th", { text: key ? vt(`channels.header.${key}`) : "" })))), tbody))), h("div", { class: "mobile-only" }, cards)),
      flush: true,
    }),
  );
}

async function setAll(ctx, disabled) {
  const accepted = await confirmDialog({
    title: vt(disabled ? "channels.disableAllTitle" : "channels.enableAllTitle"),
    description: disabled
      ? vt("channels.disableAllDesc")
      : vt("channels.enableAllDesc"),
    warning: disabled ? vt("channels.disableAllWarning") : "",
    confirmLabel: vt(disabled ? "channels.disableAll" : "channels.enableAll"),
    tone: disabled ? "danger" : "primary",
  });
  if (!accepted) return;
  try {
    const result = disabled ? await endpoints.disableAllChannels() : await endpoints.enableAllChannels();
    invalidateCatalog();
    toast(vt(disabled ? "channels.disabledAll" : "channels.enabledAll"), vt("channels.changed", { count: result.changed || 0 }));
    await ctx.reload();
  } catch (error) {
    toastError(error, vt(disabled ? "channels.disableFailed" : "channels.enableFailed"));
  }
}

function openImportModal(ctx) {
  const content = h("textarea", { name: "content", placeholder: vt("import.contentPlaceholder"), rows: 8 });
  const result = h("div", {});
  let previewedContent = "";
  let previewEntries = [];

  const applyButton = button(vt("import.apply"), {
    kind: "primary",
    disabled: true,
    onClick: async () => {
      if (!previewedContent) return;
      setBusy(applyButton, true);
      try {
        const revisions = Object.fromEntries(store.channels.map((channel) => [channel.id, channel.revision]));
        const data = await endpoints.importM3U({
          content: previewedContent,
          revisions,
          apply: true,
        });
        closeModal();
        invalidateCatalog();
        toast(vt("import.done"), vt("import.doneDetail", { created: data.created, updated: data.updated, skipped: data.skipped }));
        await ctx.reload();
      } catch (error) {
        toastError(error, vt("import.failed"));
        setBusy(applyButton, false);
        applyButton.disabled = !previewEntries.some((entry) => entry.action === "create" || entry.action === "update");
      }
    },
  });

  const previewButton = button(vt("import.preview"), {
    onClick: async () => {
      try {
        const requestedContent = content.value;
        const data = await endpoints.importM3U({ content: requestedContent, apply: false });
        if (content.value !== requestedContent) return;
        previewedContent = requestedContent;
        previewEntries = data.entries || [];
        const groups = { create: [], update: [], skip: [] };
        for (const entry of previewEntries) {
          const action = entry.action === "create" || entry.action === "update" ? entry.action : "skip";
          groups[action].push(entry);
        }
        result.replaceChildren(
          h(
            "div",
            { class: "stack" },
            notice(vt("import.parsed", { count: data.count })),
            h(
              "div",
              { class: "badge-row" },
              badge(vt("import.created", { count: data.created || 0 }), "success"),
              badge(vt("import.updated", { count: data.updated || 0 }), "warning"),
              badge(vt("import.skipped", { count: data.skipped || 0 }), data.skipped ? "danger" : "neutral"),
            ),
            h(
              "div",
              { class: "list" },
              [...groups.create, ...groups.update, ...groups.skip].slice(0, 40).map((entry) =>
                h(
                  "div",
                  { class: "list-item" },
                  h(
                    "span",
                    {},
                    h("strong", { text: entry.title || entry.suggested_id || vt("import.unrecognized") }),
                    h("small", { class: "mono", text: entry.url || "—", title: entry.url || "" }),
                    entry.note ? h("small", { text: entry.note }) : null,
                  ),
                  entry.action === "create"
                    ? badge(vt("import.create"), "success")
                    : entry.action === "update"
                      ? badge(vt("import.update"), "warning")
                      : badge(vt("import.skip"), "danger"),
                ),
              ),
            ),
          ),
        );
        applyButton.disabled = !previewEntries.some((entry) => entry.action === "create" || entry.action === "update");
      } catch (error) {
        previewedContent = "";
        previewEntries = [];
        applyButton.disabled = true;
        toastError(error, vt("import.parseFailed"));
      }
    },
  });

  content.addEventListener("input", () => {
    previewedContent = "";
    previewEntries = [];
    result.replaceChildren();
    applyButton.disabled = true;
  });

  openModal({
    title: vt("import.title"),
    description: vt("import.description"),
    body: h("div", { class: "stack" }, field(vt("import.content"), content, vt("import.contentHint")), result),
    actions: [button(vt("common.cancel"), { onClick: closeModal }), previewButton, applyButton],
  });
}
