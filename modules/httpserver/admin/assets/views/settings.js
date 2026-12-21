import { formatBytes, frag, h, icon } from "/admin/assets/core/dom.js";
import { endpoints, remembersSession, saveSession } from "/admin/assets/core/api.js";
import { LOCALE_OPTIONS, i18n, localeLabel } from "/admin/assets/core/i18n.js";
import { invalidateCatalog, store } from "/admin/assets/core/store.js";
import { expectedPublicBaseScheme } from "/admin/assets/core/tls-settings.js";
import { apiErrorDetail, vt } from "/admin/assets/core/view-i18n.js";
import { badge, button, card, field, input, notice, pageHead, select, setBusy } from "/admin/assets/ui/kit.js";
import { closeModal, confirmDialog, openModal, toast, toastError } from "/admin/assets/ui/overlay.js";
import { adminAPITokensCard } from "/admin/assets/views/api-tokens.js";
import { resolversCard } from "/admin/assets/views/resolvers.js";

const passwordEncoder = new TextEncoder();
const controlCharacter = /\p{Cc}/u;

let settingsActions = {
  onAccountUpdated: async () => {},
  onLocaleChanged: async (locale) => {
    i18n.setLocale(locale);
    return true;
  },
};

export function configureSettingsActions(actions = {}) {
  settingsActions = { ...settingsActions, ...actions };
}

export async function renderSettings(ctx) {
  const [data, apiTokens, apiTokenLogs, resolversData, egressData] = await Promise.all([
    endpoints.settings(ctx.signal),
    endpoints.adminAPITokens(ctx.signal),
    endpoints.adminAPITokenLogs(ctx.signal),
    endpoints.resolvers(ctx.signal),
    endpoints.egress(ctx.signal),
  ]);
  if (!ctx.alive()) return frag();

  const baseInput = input("public_base_url", data.public_base_url || "", { type: "url", placeholder: "https://kiln.example.com" });
  const retentionInput = input("access_log_retention_days", data.access_log_retention_days || "30", { type: "number", min: 1, max: 3650 });
  const tlsError = String(data.tls_certificate_error || "");
  const tlsToggle = h("input", {
    name: "tls_enabled",
    type: "checkbox",
    checked: Boolean(data.tls_enabled),
    disabled: Boolean(tlsError && !data.tls_enabled),
    "aria-label": i18n.t("settings.httpsToggleAria"),
  });

  const saveButton = button(i18n.t("settings.save"), { kind: "primary", iconName: "check", disabled: true });
  const touch = () => {
    ctx.markDirty(true);
    saveButton.disabled = false;
  };
  baseInput.addEventListener("input", touch);
  retentionInput.addEventListener("input", touch);
  tlsToggle.addEventListener("change", touch);

  saveButton.addEventListener("click", async () => {
    if (tlsError && tlsToggle.checked) {
      toast(i18n.t("settings.httpsCertificateError"), i18n.t("settings.httpsCertificateErrorHint"), "danger");
      tlsToggle.focus();
      return;
    }
    setBusy(saveButton, true);
    try {
      await endpoints.saveSettings(
        {
          public_base_url: baseInput.value.trim(),
          access_log_retention_days: String(retentionInput.value).trim(),
          tls_enabled: tlsToggle.checked,
        },
        data.revision,
      );
      ctx.markDirty(false);
      toast(i18n.t("settings.saved"), tlsToggle.checked === Boolean(data.tls_enabled) ? "" : i18n.t("settings.httpsRestartHint"));
      await ctx.reload();
    } catch (error) {
      toast(i18n.t("error.saveFailed"), errorDetail(error), "danger");
      setBusy(saveButton, false);
    }
  });

  const account = card({
    title: i18n.t("account.cardTitle"),
    description: i18n.t("account.cardDescription"),
    body: h(
      "div",
      { class: "list" },
      settingActionRow(
        i18n.t("account.usernameRow"),
        store.me?.username || "—",
        button(i18n.t("account.editAction"), { size: "small", iconName: "user-round-cog", onClick: openAccountSettings }),
        "accountUsername",
      ),
      settingActionRow(
        i18n.t("account.languageRow"),
        localeLabel(i18n.locale),
        button(i18n.t("account.languageAction"), { size: "small", iconName: "languages", onClick: openLanguageSettings }),
      ),
    ),
  });

  const runtime = h(
    "div",
    { class: "list" },
    runtimeRow(i18n.t("settings.listenAddress"), data.listen || "—"),
    runtimeRow(
      i18n.t("settings.playbackAuth"),
      null,
      data.play_require_auth ? badge(i18n.t("shared.enabled"), "success") : badge(i18n.t("shared.disabled"), "warning"),
    ),
    runtimeRow(i18n.t("settings.corsOrigins"), (data.cors_origins || []).join(" · ") || i18n.t("shared.sameOrigin")),
    runtimeRow(i18n.t("settings.publicHosts"), (data.public_hosts || []).join(" · ") || i18n.t("shared.unrestricted")),
    runtimeRow(i18n.t("settings.serviceVersion"), store.version || "—"),
  );

  const splitMode = Boolean(data.tls_split_listen);
  const expectedScheme = () => expectedPublicBaseScheme(tlsToggle.checked, splitMode);
  const advisories = h("div", { class: "stack", "aria-live": "polite" });

  const fixBaseScheme = button(i18n.t("settings.httpsBaseMismatchAction"), {
    size: "small",
    iconName: "pencil",
    onClick: () => {
      try {
        const scheme = expectedScheme();
        if (!scheme) return;
        const raw = baseInput.value.trim();
        new URL(raw);
        baseInput.value = raw.replace(/^[a-z][a-z0-9+.-]*:/i, scheme);
        touch();
        syncAdvisories();
      } catch {
        toast(i18n.t("settings.httpsBaseMismatch"), "", "danger");
      }
    },
  });

  const syncAdvisories = () => {
    const turningOn = tlsToggle.checked && !data.tls_enabled;
    let mismatch = false;
    try {
      const scheme = expectedScheme();
      mismatch = Boolean(scheme) && new URL(baseInput.value.trim()).protocol !== scheme;
    } catch {
      mismatch = false;
    }
    advisories.replaceChildren(
      ...[
        turningOn && !splitMode ? notice(i18n.t("settings.httpsPlayerWarning"), "warning", "triangle-alert") : null,
        turningOn && splitMode ? notice(i18n.t("settings.httpsSplitActiveHint"), "info", "info") : null,
        mismatch ? h("div", { class: "stack" }, notice(i18n.t("settings.httpsBaseMismatch"), "warning", "link"), fixBaseScheme) : null,
      ].filter(Boolean),
    );
  };
  tlsToggle.addEventListener("change", syncAdvisories);
  baseInput.addEventListener("input", syncAdvisories);
  syncAdvisories();

  const https = card({
    title: i18n.t("settings.httpsTitle"),
    description: i18n.t("settings.httpsDescription"),
    body: h(
      "div",
      { class: "list" },
      h(
        "label",
        { class: "list-item check-row" },
        h("span", {}, h("strong", { text: i18n.t("settings.httpsToggle") }), h("small", { class: "muted", text: i18n.t("settings.httpsToggleHint") })),
        tlsToggle,
      ),
      advisories,
      runtimeRow(
        i18n.t("settings.httpsSplit"),
        null,
        splitMode ? badge(data.tls_listen || i18n.t("shared.enabled"), "success") : badge(i18n.t("shared.disabled"), "warning"),
      ),
      h("p", { class: "field-hint", text: i18n.t(splitMode ? "settings.httpsSplitOnHint" : "settings.httpsSplitOffHint") }),
      runtimeRow(
        i18n.t("settings.httpsCertificate"),
        null,
        data.tls_certificate_error
          ? badge(i18n.t("settings.httpsCertificateError"), "danger")
          : badge(
              i18n.t(data.tls_certificate_source === "file" ? "settings.httpsCertificateFile" : "settings.httpsCertificateSelfSigned"),
              data.tls_certificate_source === "file" ? "success" : "warning",
            ),
      ),
      tlsError ? notice(i18n.t("settings.httpsCertificateErrorHint"), "danger", "triangle-alert") : null,
      stackedRow(i18n.t("settings.httpsCertificateHosts"), (data.tls_certificate_hosts || []).join(" · ") || "—"),
      runtimeRow(i18n.t("settings.httpsCertificateExpiry"), formatExpiry(data.tls_certificate_expires_at)),
      data.tls_certificate_path ? stackedRow(i18n.t("settings.httpsCertificatePath"), data.tls_certificate_path) : null,
      data.tls_certificate_source === "self-signed" ? h("p", { class: "field-hint", text: i18n.t("settings.httpsTrustHint") }) : null,
    ),
  });

  return frag(
    pageHead(i18n.t("settings.title"), i18n.t("settings.description"), [saveButton]),
    h(
      "div",
      { class: "stack" },
      account,
      adminAPITokensCard(ctx, apiTokens, apiTokenLogs, data.public_base_url),
      resolversCard(ctx, resolversData, egressData),
      backupCard(ctx),
      h(
        "div",
        { class: "split" },
        card({
          title: i18n.t("settings.linksTitle"),
          body: h(
            "div",
            { class: "stack" },
            field(i18n.t("settings.publicBaseURL"), baseInput, i18n.t("settings.publicBaseURLHint")),
            field(i18n.t("settings.retentionDays"), retentionInput, i18n.t("settings.retentionDaysHint")),
          ),
        }),
        card({
          title: i18n.t("settings.runtimeTitle"),
          description: i18n.t("settings.runtimeDescription"),
          body: runtime,
        }),
      ),
      https,
    ),
  );
}

export function openAccountSettings() {
  const originalUsername = store.me?.username || "";
  const username = h("input", {
    id: "account-username",
    name: "username",
    value: originalUsername,
    autocomplete: "username",
    autofocus: true,
  });
  const currentPassword = h("input", {
    id: "account-current-password",
    name: "current_password",
    type: "password",
    autocomplete: "current-password",
  });
  const newPassword = h("input", {
    id: "account-new-password",
    name: "new_password",
    type: "password",
    autocomplete: "new-password",
  });
  const confirmPassword = h("input", {
    id: "account-confirm-password",
    name: "confirm_password",
    type: "password",
    autocomplete: "new-password",
  });

  const controls = { username, currentPassword, newPassword, confirmPassword };
  const errors = Object.fromEntries(Object.keys(controls).map((name) => [name, h("p", { class: "field-error", role: "status" })]));
  const formError = h("p", { class: "form-error", role: "alert", "aria-atomic": "true" });
  const save = button(i18n.t("account.save"), { kind: "primary", type: "submit", disabled: true });
  const saveLabel = save.querySelector("span");
  const touched = new Set();
  const serverErrors = { username: "", currentPassword: "", newPassword: "", confirmPassword: "", form: "" };
  let submitting = false;

  const validate = () => validateAccountChange(
    {
      username: username.value,
      currentPassword: currentPassword.value,
      newPassword: newPassword.value,
      confirmPassword: confirmPassword.value,
    },
    originalUsername,
  );

  const paint = (showAll = false) => {
    const state = validate();
    for (const [name, control] of Object.entries(controls)) {
      const errorKey = serverErrors[name] || state.errors[name];
      const visible = Boolean(errorKey && (showAll || touched.has(name)));
      errors[name].textContent = visible ? i18n.t(errorKey) : "";
      control.toggleAttribute("aria-invalid", visible);
      control.disabled = submitting;
    }
    formError.textContent = serverErrors.form ? i18n.t(serverErrors.form) : "";
    save.disabled = submitting || !state.valid;
    saveLabel.textContent = i18n.t(submitting ? "account.saving" : "account.save");
    return state;
  };

  const accountField = (name, label, control, hint = "") => {
    const errorId = `${control.id}-error`;
    errors[name].id = errorId;
    control.setAttribute("aria-describedby", [hint && `${control.id}-hint`, errorId].filter(Boolean).join(" "));
    return h(
      "div",
      { class: "field" },
      h("label", { class: "field-label", htmlFor: control.id, text: label }),
      control,
      hint ? h("p", { class: "field-hint", id: `${control.id}-hint`, text: hint }) : null,
      errors[name],
    );
  };

  for (const [name, control] of Object.entries(controls)) {
    control.addEventListener("blur", () => {
      touched.add(name);
      paint();
    });
    control.addEventListener("input", () => {
      serverErrors[name] = "";
      serverErrors.form = "";
      paint();
    });
  }

  const form = h(
    "form",
    { class: "stack", novalidate: true },
    accountField("username", i18n.t("account.username"), username, i18n.t("account.usernameHint")),
    accountField("currentPassword", i18n.t("account.currentPassword"), currentPassword),
    accountField("newPassword", i18n.t("account.newPassword"), newPassword, i18n.t("account.newPasswordHint")),
    accountField("confirmPassword", i18n.t("account.confirmPassword"), confirmPassword),
    notice(i18n.t("account.securityNotice"), "info", "shield-check"),
    formError,
  );
  form.id = "account-settings-form";
  save.setAttribute("form", form.id);

  form.addEventListener("submit", async (event) => {
    event.preventDefault();
    if (submitting) return;
    const state = paint(true);
    if (!state.valid) {
      const first = Object.keys(controls).find((name) => state.errors[name]);
      controls[first]?.focus();
      return;
    }

    submitting = true;
    paint(true);
    const remember = remembersSession();
    try {
      const result = await endpoints.updateCredentials({
        username: state.username,
        current_password: currentPassword.value,
        new_password: newPassword.value,
      });
      saveSession(result.token, result.expires_at, remember);
      store.me = { ...store.me, username: result.username, role: result.role || store.me?.role };
      closeModal();
      await settingsActions.onAccountUpdated(result);
      toast(i18n.t("account.saved"));
    } catch (error) {
      const failure = classifyAccountError(error);
      if (failure.field) {
        touched.add(failure.field);
        serverErrors[failure.field] = failure.key;
        controls[failure.field].focus();
        controls[failure.field].select();
      } else {
        serverErrors.form = failure.key;
      }
    } finally {
      submitting = false;
      paint();
    }
  });

  openModal({
    title: i18n.t("account.modalTitle"),
    description: i18n.t("account.modalDescription"),
    body: form,
    actions: [button(i18n.t("shared.cancel"), { onClick: closeModal }), save],
  });
  requestAnimationFrame(() => username.focus());
  paint();
}

export function openLanguageSettings() {
  const language = select(
    "locale",
    LOCALE_OPTIONS.map((option) => [option.value, option.label]),
    i18n.locale,
  );
  const apply = button(i18n.t("shared.apply"), { kind: "primary", disabled: true });
  language.addEventListener("change", () => {
    apply.disabled = language.value === i18n.locale;
  });
  apply.addEventListener("click", async () => {
    if (language.value === i18n.locale) return;
    const applied = await settingsActions.onLocaleChanged(language.value);
    if (applied === false) {
      openLanguageSettings();
      return;
    }
    closeModal();
  });

  openModal({
    title: i18n.t("language.modalTitle"),
    description: i18n.t("language.modalDescription"),
    body: field(i18n.t("language.field"), language, i18n.t("language.hint")),
    actions: [button(i18n.t("shared.cancel"), { onClick: closeModal }), apply],
  });
  requestAnimationFrame(() => language.focus());
}

export function validateAccountChange(values, originalUsername) {
  const rawUsername = String(values.username || "");
  const username = rawUsername.trim();
  const currentPassword = String(values.currentPassword || "");
  const newPassword = String(values.newPassword || "");
  const confirmPassword = String(values.confirmPassword || "");
  const errors = { username: "", currentPassword: "", newPassword: "", confirmPassword: "" };
  const usernameLength = [...username].length;

  if (!username) errors.username = "account.error.usernameRequired";
  else if (usernameLength > 64) errors.username = "account.error.usernameLength";
  else if (controlCharacter.test(rawUsername)) errors.username = "account.error.usernameControl";
  if (!currentPassword) errors.currentPassword = "account.error.currentPasswordRequired";
  const passwordBytes = passwordEncoder.encode(newPassword).byteLength;
  if (newPassword && (passwordBytes < 8 || passwordBytes > 72)) errors.newPassword = "account.error.passwordLength";
  if (newPassword !== confirmPassword) errors.confirmPassword = "account.error.passwordMismatch";

  const changed = username !== originalUsername || Boolean(newPassword);
  return {
    username,
    errors,
    changed,
    valid: changed && !Object.values(errors).some(Boolean),
  };
}

function classifyAccountError(error) {
  if (error?.code === "current_password_invalid") return { key: "account.error.currentPasswordInvalid", field: "currentPassword" };
  if (error?.code === "username_taken") return { key: "account.error.usernameTaken", field: "username" };
  if (error?.code === "conflict" || error?.status === 409) return { key: "account.error.conflict", field: "" };
  if (error?.code === "too_many_requests" || error?.status === 429) return { key: "account.error.rateLimited", field: "" };
  if (error?.code === "invalid_request" || error?.status === 400 || error?.status === 422) {
    return { key: "account.error.invalidRequest", field: "" };
  }
  return { key: "account.error.unavailable", field: "" };
}

function errorDetail(error) {
  return error?.requestId ? i18n.t("shared.requestId", { id: error.requestId }) : i18n.t("error.tryAgain");
}

function settingActionRow(label, value, action, marker = "") {
  const valueAttrs = { class: "muted", text: value };
  if (marker) valueAttrs.dataset = { [marker]: "" };
  return h(
    "div",
    { class: "list-item" },
    h("span", {}, h("strong", { text: label }), h("small", valueAttrs)),
    action,
  );
}

function formatExpiry(raw) {
  if (!raw) return "—";
  const parsed = new Date(raw);
  return Number.isNaN(parsed.getTime()) ? raw : parsed.toLocaleDateString(i18n.locale);
}

function stackedRow(label, value) {
  return h("div", { class: "list-item" }, h("span", {}, h("strong", { text: label }), h("small", { class: "mono", text: value })));
}

function runtimeRow(label, value, node = null) {
  return h(
    "div",
    { class: "list-item" },
    h("span", {}, h("strong", { text: label })),
    node || h("span", { class: "mono muted truncate", text: value }),
  );
}

const MAX_BACKUP_FILE_BYTES = 32 * 1024 * 1024;
const RELOAD_SECTIONS = { egress: "backup.reloadEgress", resolvers: "backup.reloadResolvers", epg_sources: "backup.reloadEPG" };

function backupCard(ctx) {
  const exportBtn = button(vt("backup.export"), {
    size: "small",
    iconName: "download",
    onClick: async () => {
      setBusy(exportBtn, true);
      try {
        const content = await endpoints.exportBackup();
        const stamp = new Date().toISOString().slice(0, 10);
        const url = URL.createObjectURL(new Blob([content], { type: "application/json" }));
        const anchor = h("a", { href: url, download: `kiln-backup-${stamp}.json` });
        anchor.click();
        setTimeout(() => URL.revokeObjectURL(url), 0);
        toast(vt("backup.exported"), vt("backup.privacyNotice"));
      } catch (error) {
        toastError(error, vt("backup.exportFailed"));
      } finally {
        setBusy(exportBtn, false);
      }
    },
  });

  const restoreBtn = button(vt("backup.restore"), {
    size: "small",
    iconName: "file-up",
    onClick: () => openRestoreBackupModal(ctx),
  });

  return card({
    title: vt("backup.title"),
    description: vt("backup.description"),
    action: h("div", { class: "row-actions" }, restoreBtn, exportBtn),
    body: h(
      "div",
      { class: "stack" },
      stackedRow(vt("backup.scopeRow"), vt("backup.scopeValue")),
      notice(vt("backup.securityNotice"), "info", "shield-check"),
      notice(vt("backup.privacyNotice"), "warning", "triangle-alert"),
    ),
  });
}

function restoreErrorText(error) {
  if (error?.status === 413) {
    const server = String(error?.message || "").trim();
    return server ? vt("error.withDetail", { summary: vt("backup.tooLargeServer"), detail: server }) : vt("backup.tooLargeServer");
  }
  return apiErrorDetail(error) || error?.message || vt("backup.restoreFailed");
}

function restoreWarnings(warnings) {
  if (!warnings?.length) return null;
  return h(
    "div",
    { class: "notice notice-warning notice-block" },
    icon("triangle-alert", 18),
    h(
      "div",
      { class: "notice-list" },
      h("strong", { text: vt("backup.warningsTitle", { count: warnings.length }) }),
      h("span", { text: vt("backup.warningsHint") }),
      h("ul", {}, warnings.map((warning) => h("li", { class: "mono", text: warning }))),
    ),
  );
}

function restoreReloadErrors(sections) {
  if (!sections?.length) return null;
  const names = sections.map((section) => (RELOAD_SECTIONS[section] ? vt(RELOAD_SECTIONS[section]) : section));
  return notice(vt("backup.reloadFailed", { sections: names.join(vt("common.listSeparator")) }), "danger", "circle-alert");
}

function openRestoreResult(res) {
  const reloadErrors = res.reload_errors || [];
  openModal({
    title: vt("backup.restored"),
    description: reloadErrors.length ? "" : vt("backup.restoredHint"),
    body: h(
      "div",
      { class: "stack" },
      restoreReloadErrors(reloadErrors),
      restoreWarnings(res.warnings),
      res.tls_restart_required ? notice(i18n.t("settings.httpsRestartHint"), "warning", "info") : null,
    ),
    actions: [button(vt("common.close"), { kind: "primary", onClick: closeModal })],
  });
}

function openRestoreBackupModal(ctx) {
  let parsedBundle = null;
  let preview = null;
  let previewToken = 0;

  const modeSelect = select("restore_mode", [
    ["merge", vt("backup.modeMerge")],
    ["replace", vt("backup.modeReplace")],
  ], "merge");
  const replaceWarning = notice(vt("backup.replaceWarning"), "warning", "triangle-alert");
  replaceWarning.hidden = true;

  const filename = h("strong", { text: vt("backup.drop") });
  const picker = h("input", { type: "file", accept: ".json,application/json", class: "sr-only" });
  const previewBox = h("div", { class: "stack" });

  const runPreview = async () => {
    const token = (previewToken += 1);
    preview = null;
    applyBtn.disabled = true;
    if (!parsedBundle) {
      previewBox.replaceChildren();
      return;
    }
    previewBox.replaceChildren(notice(vt("backup.previewing"), "info", "info"));
    try {
      const res = await endpoints.restoreBackup({
        bundle: parsedBundle,
        mode: modeSelect.value,
        apply: false,
      });
      if (token !== previewToken) return;
      const sum = res.summary || {};
      const sectionRow = (labelKey, counts) =>
        runtimeRow(
          vt(labelKey),
          vt("backup.counts", {
            created: counts?.created || 0,
            updated: counts?.updated || 0,
            deleted: counts?.deleted || 0,
            total: counts?.total || 0,
          }),
        );
      previewBox.replaceChildren(
        notice(vt("backup.previewReady"), "success", "circle-check"),
        h(
          "div",
          { class: "list" },
          sectionRow("backup.sectionChannels", sum.channels),
          sectionRow("backup.sectionResolvers", sum.resolvers),
          sectionRow("backup.sectionProxies", sum.proxies),
          sectionRow("backup.sectionRules", sum.rules),
          sectionRow("backup.sectionEPG", sum.epg_sources),
          runtimeRow(vt("backup.sectionSettings"), vt("backup.settingsCount", { count: sum.settings_changed || 0 })),
        ),
        restoreWarnings(res.warnings),
        res.preserved_secrets > 0 ? notice(vt("backup.secretsPreserved", { count: res.preserved_secrets }), "info", "shield-check") : null,
        res.missing_secrets > 0 ? notice(vt("backup.secretsMissing", { count: res.missing_secrets }), "warning", "triangle-alert") : null,
        res.tls_restart_required ? notice(i18n.t("settings.httpsRestartHint"), "warning", "info") : null,
      );
      preview = { mode: modeSelect.value, summary: sum };
      applyBtn.disabled = false;
    } catch (error) {
      if (token !== previewToken) return;
      previewBox.replaceChildren(notice(restoreErrorText(error), "danger", "circle-alert"));
    }
  };

  const showConflict = () => {
    preview = null;
    previewToken += 1;
    applyBtn.disabled = true;
    previewBox.replaceChildren(
      notice(vt("backup.conflict"), "warning", "triangle-alert"),
      h("div", { class: "row-actions" }, button(vt("backup.previewAgain"), { iconName: "refresh-cw", onClick: runPreview })),
    );
  };

  const confirmReplace = () => {
    const deleted = (section) => preview?.summary?.[section]?.deleted || 0;
    return confirmDialog({
      title: vt("backup.replaceConfirmTitle"),
      description: vt("backup.replaceConfirmDescription", {
        channels: deleted("channels"),
        resolvers: deleted("resolvers"),
        proxies: deleted("proxies"),
        rules: deleted("rules"),
        epg: deleted("epg_sources"),
      }),
      warning: vt("backup.replaceConfirmWarning"),
      confirmLabel: vt("backup.replaceConfirm"),
    });
  };

  const applyBtn = button(vt("backup.apply"), {
    kind: "primary",
    iconName: "check",
    disabled: true,
    onClick: async () => {
      if (!parsedBundle || !preview || preview.mode !== modeSelect.value) return;
      const mode = preview.mode;
      if (mode === "replace") {
        const accepted = await confirmReplace();
        showRestoreModal();
        if (!accepted) return;
      }
      setBusy(applyBtn, true);
      let res;
      try {
        res = await endpoints.restoreBackup({ bundle: parsedBundle, mode, apply: true });
      } catch (error) {
        setBusy(applyBtn, false);
        if (error?.status === 409) {
          showConflict();
          return;
        }
        if (error?.status === 413) {
          applyBtn.disabled = true;
          previewBox.replaceChildren(notice(restoreErrorText(error), "danger", "circle-alert"));
          return;
        }
        toastError(error, vt("backup.restoreFailed"), { serverDetail: true });
        return;
      }
      invalidateCatalog();
      closeModal();
      await ctx.reload().catch((error) => toastError(error, i18n.t("error.pageLoadTitle")));
      if (res.warnings?.length || res.reload_errors?.length) {
        openRestoreResult(res);
        return;
      }
      toast(vt("backup.restored"), res.tls_restart_required ? i18n.t("settings.httpsRestartHint") : vt("backup.restoredHint"));
    },
  });

  const selectFile = async (file) => {
    if (!file) return;
    filename.textContent = file.name;
    parsedBundle = null;
    preview = null;
    previewToken += 1;
    applyBtn.disabled = true;
    if (file.size > MAX_BACKUP_FILE_BYTES) {
      previewBox.replaceChildren(notice(vt("backup.tooLarge", { size: formatBytes(file.size) }), "danger", "circle-alert"));
      return;
    }
    try {
      const data = JSON.parse(await file.text());
      if (data?.kiln === "configuration-backup" && typeof data?.version === "number") {
        parsedBundle = data;
      }
    } catch {
      parsedBundle = null;
    }
    if (!parsedBundle) {
      previewToken += 1;
      previewBox.replaceChildren(notice(vt("backup.invalidFile"), "danger", "circle-alert"));
      return;
    }
    await runPreview();
  };

  picker.addEventListener("change", () => selectFile(picker.files?.[0]));
  modeSelect.addEventListener("change", () => {
    replaceWarning.hidden = modeSelect.value !== "replace";
    if (parsedBundle) runPreview();
  });

  const dropzone = h(
    "label",
    {
      class: "file-dropzone",
      onDragOver: (event) => {
        event.preventDefault();
        dropzone.classList.add("is-dragging");
      },
      onDragLeave: () => dropzone.classList.remove("is-dragging"),
      onDrop: (event) => {
        event.preventDefault();
        dropzone.classList.remove("is-dragging");
        selectFile(event.dataTransfer?.files?.[0]);
      },
    },
    picker,
    icon("file-up", 28),
    h("span", { class: "file-dropzone-copy" }, filename, h("span", { text: vt("backup.dropHint") })),
  );

  const body = h(
    "div",
    { class: "stack" },
    field(vt("backup.mode"), modeSelect),
    replaceWarning,
    dropzone,
    previewBox,
  );
  const cancelBtn = button(i18n.t("shared.cancel"), { onClick: closeModal });

  const showRestoreModal = () => openModal({
    title: vt("backup.restoreTitle"),
    description: vt("backup.restoreDescription"),
    body,
    actions: [cancelBtn, applyBtn],
  });
  showRestoreModal();
}
