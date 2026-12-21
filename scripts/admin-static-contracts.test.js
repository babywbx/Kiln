import assert from "node:assert/strict";
import test from "node:test";

import { expectedPublicBaseScheme } from "../modules/httpserver/admin/assets/core/tls-settings.js";
import { lucideIcons } from "../modules/httpserver/admin/assets/third_party/lucide-icons.mjs";
import { listAdminJSFiles, readAsset, readRepoFile } from "./helpers/admin-test-harness.mjs";

const [app, css, i18n, viewI18n, egressStatus, kit, overlay, overview, channels, detail, egressView, settings, accessView, apiTokensView, resolversView, probeGo, dockerfile, demo, jsFiles] = await Promise.all([
  readAsset("app.js"), readAsset("app.css"), readAsset("core/i18n.js"), readAsset("core/view-i18n.js"),
  readAsset("core/egress-status.js"), readAsset("ui/kit.js"), readAsset("ui/overlay.js"),
  readAsset("views/overview.js"), readAsset("views/channels.js"), readAsset("views/channel-detail.js"),
  readAsset("views/egress.js"), readAsset("views/settings.js"), readAsset("views/access.js"), readAsset("views/api-tokens.js"),
  readAsset("views/resolvers.js"),
  readRepoFile("modules/httpserver/egress_probe.go"), readRepoFile("deploy/docker/Dockerfile"), readRepoFile("scripts/demo-admin-ui.mjs"),
  listAdminJSFiles(),
]);

function bodyOfKit(signature) {
  const start = kit.indexOf(signature);
  assert.notEqual(start, -1, `${signature} is missing from kit.js`);
  return kit.slice(start, kit.indexOf("\n}", start));
}

test("every button factory that renders an icon records it for setBusy", () => {
  for (const factory of ["export function button(", "export function iconButton("]) {
    assert.match(bodyOfKit(factory), /dataset:\s*(\{[^}]*icon:|iconName \?)/, `${factory} must set dataset.icon so setBusy swaps the icon instead of prepending a second one`);
  }
});

test("iconButton records its icon size and renders at that size", () => {
  const body = bodyOfKit("export function iconButton(");
  assert.match(body, /const size = options\.size \|\| 18;/);
  assert.match(body, /iconSize:\s*String\(size\)/);
  assert.match(body, /icon\(iconName,\s*size\)/);
});

test("setBusy swaps and restores the icon at its recorded size", () => {
  const body = bodyOfKit("export function setBusy(");
  assert.match(body, /const size = Number\(control\.dataset\.iconSize\) \|\| 16;/);
  assert.match(body, /icon\("loader-circle",\s*size\)/);
  assert.match(body, /spinning\.replaceWith\(icon\(name,\s*size\)\)/);
});

const centeredCopy = [
  [i18n, ["error.tryAgain", "egress.proxy.emptyDescription", "egress.rule.emptyDescription", "epg.emptySourcesDescription", "epg.match.emptyDescription", "overview.session.emptyDescription"]],
  [viewI18n, ["access.emptyLogsHint", "access.emptyTokensHint", "apiToken.auditEmptyHint", "apiToken.emptyHint", "channel.dormantHint", "channel.noCandidatesHint", "channel.noLogosHint", "channels.emptyHint", "channels.noMatchHint", "resolver.emptyHint"]],
];

test("copy rendered inside centered empty states carries no sentence-final period", () => {
  const offenders = [];
  for (const [source, keys] of centeredCopy) {
    for (const key of keys) {
      for (const match of source.matchAll(new RegExp(`"${key.replaceAll(".", "\\.")}":\\s*"([^"]*)"`, "g"))) {
        if (/[。．.]$/.test(match[1])) offenders.push(`${key} → ${match[1]}`);
      }
    }
  }
  assert.deepEqual(offenders, [], "a trailing full-width period leaves empty space that pulls centered text off axis");
});

test("every centered key still exists in all three locales", () => {
  for (const [source, keys] of centeredCopy) {
    for (const key of keys) {
      assert.equal([...source.matchAll(new RegExp(`"${key.replaceAll(".", "\\.")}":`, "g"))].length, 3, `${key} must be translated in every locale`);
    }
  }
});

test("centered and metric copy balances its line breaks", () => {
  const lines = css.split("\n");
  for (const selector of [".empty-state p", ".metric-label", ".metric-meta"]) {
    const rule = lines.find((line) => line.startsWith(`${selector} `) || line.startsWith(`${selector}{`));
    assert.ok(rule, `${selector} rule is missing from app.css`);
    assert.match(rule, /text-wrap:\s*balance/, `${selector} needs balanced wrapping so short copy does not leave an orphan word`);
  }
});

test("the channel row toggle warms up an idle channel and stops a live session", () => {
  assert.match(channels, /const active = Boolean\(sessionFor\(channel\.id\)\)/);
  assert.match(channels, /await endpoints\.stopSession\(channel\.id\)/);
  assert.match(channels, /await endpoints\.warmupChannel\(channel\.id\)/);
  assert.match(channels, /iconButton\(active \? "square" : "play"/);
  assert.match(channels, /iconName: active \? "square" : "play"/);
  assert.match(channels, /vt\(active \? "channels\.stopNamed" : "channels\.startNamed"/);
});

test("both layouts share the toggle and repaint it when the session state changes", () => {
  assert.match(channels, /class: "row-actions" \},\s*entry\.toggle,/);
  assert.match(channels, /class: "record-actions" \},[\s\S]*?entry\.cardToggle,/);
  assert.match(channels, /entry\.toggle = swap\(entry\.toggle, rowToggle\(entry\.channel\)\)/);
  assert.match(channels, /entry\.cardToggle = swap\(entry\.cardToggle, cardToggle\(entry\.channel\)\)/);
  assert.match(channels, /document\.activeElement === control \|\| control\.dataset\.restoreFocus === "true"/);
  assert.match(channels, /if \(restoreFocus\) next\.focus\(\)/);
});

test("the channel name opens the preview instead of routing to the configuration page", () => {
  assert.match(channels, /class: "cell-link", type: "button"[^)]*onClick: \(\) => previewChannel\(channel\)/);
  assert.doesNotMatch(channels, /class: "cell-link", href/);
  assert.match(channels, /h\("td", \{\}, previewCell\(channel\)\)/);
  assert.match(channels, /class: "record-head" \}, previewCell\(channel\)/);
  assert.match(channels, /linkButton\(vt\("channels\.configure"\), route/);
  assert.match(channels, /linkButton\(vt\("channels\.configureChannel"\), route/);
});

test("the configuration page keeps its own preview entry", () => {
  assert.match(detail, /vt\("channel\.openPreview"\)[^;]*onClick: \(\) => previewChannel\(channel\)/);
});

test("the redirect upgrade setting is editable and affects source checks", () => {
  assert.match(detail, /const upgradeRedirectsInput = h\("input", \{ name: "upgrade_insecure_redirects", type: "checkbox"/);
  assert.match(detail, /upgrade_insecure_redirects: upgradeRedirectsInput\.checked/);
  assert.match(detail, /headersInput, upgradeRedirectsInput, packagerSelect/);
  assert.match(detail, /vt\("channel\.upgradeRedirects"\)/);
});

test("the channel cell stays styled once it becomes a button", () => {
  assert.match(css, /button\.cell-link\s*\{[^}]*background:\s*none[^}]*cursor:\s*pointer/);
  assert.match(css, /button\.cell-link:disabled\s*\{[^}]*cursor:\s*default/);
  assert.match(css, /\.cell-link:hover:not\(:disabled\) strong/);
});

test("checkboxes keep fixed geometry and do not inherit text-field hover paint", () => {
  assert.match(css, /input:not\(\[type="checkbox"\]\),\s*select,\s*textarea\s*\{/);
  assert.match(css, /input:not\(\[type="checkbox"\]\):hover,\s*select:hover,\s*textarea:hover\s*\{/);
  const checkbox = css.match(/\.check-row input\[type="checkbox"\]\s*\{([^}]*)\}/);
  assert.ok(checkbox, "expected a dedicated checkbox rule");
  assert.match(checkbox[1], /appearance:\s*none/);
  assert.match(checkbox[1], /width:\s*17px/);
  assert.match(checkbox[1], /height:\s*17px/);
  assert.match(checkbox[1], /padding:\s*0/);
  assert.match(css, /\.check-row input\[type="checkbox"\]:checked\s*\{/);
});

test("egress tables stack vertically instead of sharing a narrow row", () => {
  assert.doesNotMatch(egressView, /class:\s*"split-even"/);
});

test("a reachable but throttled path is reported as a failure, not a success", () => {
  assert.match(egressStatus, /slow: "egress\.outcome\.slow"/, "the slow verdict needs its own message");
  assert.equal((i18n.match(/"egress\.outcome\.slow"/g) || []).length, 3, "every locale must carry the verdict");
});

test("the operator sees the measured rate, not just a green tick", () => {
  assert.match(egressStatus, /export function egressThroughputLabel/);
  assert.match(egressView, /egressThroughputLabel\(result\)/, "the success notice must carry the number");
  assert.equal((i18n.match(/"egress\.result\.throughput"/g) || []).length, 3);
});

test("the probe refuses to judge a response too small to measure", () => {
  assert.match(probeGo, /probeSampleMinimum\s*=\s*256\s*<<\s*10/, "a small page cannot prove a path carries media");
  assert.match(probeGo, /sample\.bytes >= probeSampleMinimum/);
  assert.match(probeGo, /probeSampleBytes\s*=\s*4\s*<<\s*20/, "the sample must stay bounded");
});

test("the verdict threshold is configurable and can be turned off", () => {
  assert.match(probeGo, /case configured < 0:\n\t\treturn 0/, "a negative floor disables the verdict");
  assert.match(probeGo, /case configured == 0:\n\t\treturn probeDefaultFloor/);
});

const httpsKeys = [
  "settings.httpsTitle", "settings.httpsDescription", "settings.httpsToggle", "settings.httpsToggleAria",
  "settings.httpsToggleHint", "settings.httpsRestartHint", "settings.httpsCertificate", "settings.httpsCertificateFile",
  "settings.httpsCertificateSelfSigned", "settings.httpsCertificateError", "settings.httpsCertificateErrorHint",
  "settings.httpsCertificateHosts", "settings.httpsCertificateExpiry", "settings.httpsCertificatePath",
  "settings.httpsTrustHint", "settings.httpsSplit", "settings.httpsSplitOnHint", "settings.httpsSplitOffHint",
  "settings.httpsSplitActiveHint", "settings.httpsPlayerWarning", "settings.httpsBaseMismatch", "settings.httpsBaseMismatchAction",
];

test("every HTTPS settings string is translated in all three locales", () => {
  for (const key of httpsKeys) {
    assert.equal([...i18n.matchAll(new RegExp(`"${key.replaceAll(".", "\\.")}":`, "g"))].length, 3, `${key} must exist in zh-Hans, zh-Hant, and en`);
  }
});

test("the HTTPS toggle travels with the settings save instead of applying silently", () => {
  assert.match(settings, /h\(\s*"label",\s*\{ class: "list-item check-row" \}/, "the visible row and checkbox must share one label target");
  assert.match(settings, /tls_enabled: tlsToggle\.checked/, "saving settings must carry the toggle state");
  assert.match(settings, /tlsToggle\.addEventListener\("change", touch\)/, "flipping the toggle must arm the save button");
  assert.match(settings, /settings\.httpsRestartHint/, "the operator must be told a restart is required");
});

test("the certificate host list stacks instead of colliding with its label", () => {
  assert.match(settings, /stackedRow\(i18n\.t\("settings\.httpsCertificateHosts"\)/, "a long host list needs its own line");
});

test("HTTPS cannot be enabled while its certificate is unavailable", () => {
  assert.match(settings, /disabled: Boolean\(tlsError && !data\.tls_enabled\)/);
  assert.match(settings, /if \(tlsError && tlsToggle\.checked\)/);
  assert.match(settings, /notice\(i18n\.t\("settings\.httpsCertificateErrorHint"\), "danger"/);
});

test("core and full healthchecks execute Kiln directly without a shell or TLS helper", () => {
  const runtime = dockerfile.split(" AS runtime-base\n")[1].split("\nFROM ")[0];
  assert.match(runtime, /^  CMD \["\/usr\/local\/bin\/kiln", "-healthcheck", "local"\]$/m);
});

test("the sidebar status dot keeps its place while only the copy centres", () => {
  assert.match(css, /\.instance \.dot \{ position: absolute; left: 11px; \}/, "the dot stays pinned to the left edge");
  assert.match(css, /\.instance > span:not\(\.dot\)/, "centring must not also pad the dot into an ellipse");
});

test("a flush card body is flush at the top too", () => {
  assert.match(css, /\.card > \.card-body\.is-flush:first-child \{ padding: 0; \}/);
});

test("enabling HTTPS explains how the listener mode affects playback", () => {
  assert.match(settings, /turningOn && !splitMode \? notice\(i18n\.t\("settings\.httpsPlayerWarning"\)/);
  assert.match(settings, /turningOn && splitMode \? notice\(i18n\.t\("settings\.httpsSplitActiveHint"\)/);
});

test("the public base scheme follows the active listener surface", () => {
  assert.equal(expectedPublicBaseScheme(false, false), "http:");
  assert.equal(expectedPublicBaseScheme(true, false), "https:");
  assert.equal(expectedPublicBaseScheme(true, true), null, "split mode accepts either listener");
  assert.match(settings, /settings\.httpsBaseMismatch/);
  assert.match(settings, /raw\.replace\(\/\^\[a-z\]\[a-z0-9\+\.\-\]\*:\/i, scheme\)/);
});

test("the console shows the active certificate path", () => {
  assert.match(settings, /settings\.httpsCertificatePath/);
  assert.match(settings, /data\.tls_certificate_source === "self-signed" \? h\("p", \{ class: "field-hint", text: i18n\.t\("settings\.httpsTrustHint"\) \}\)/);
});

test("an empty advisory stack does not leave a double gap in the card", () => {
  assert.match(css, /\.stack:empty \{ display: none; \}/);
});

const iconPatterns = [/\bicon\(\s*["']([^"']+)["']/g, /\biconName:\s*["']([^"']+)["']/g, /\btrailingIcon:\s*["']([^"']+)["']/g, /\bicon:\s*["']([^"']+)["']/g];

test("every statically referenced admin icon exists in the bundled subset", () => {
  const missing = [];
  for (const { relPath, source } of jsFiles) {
    for (const pattern of iconPatterns) {
      for (const match of source.matchAll(pattern)) {
        if (!lucideIcons[match[1]]) missing.push(`${relPath}: ${match[1]}`);
      }
    }
  }
  assert.deepEqual(missing, []);
});

test("M3U import uses direct source URLs without a legacy upstream selector", () => {
  assert.doesNotMatch(channels, /default_upstream|import\.defaultUpstream|import\.chooseUpstream/);
  assert.doesNotMatch(channels, /entries:\s*parsed/);
  assert.match(channels, /content:\s*previewedContent/);
  assert.match(channels, /entry\.action/);
  assert.doesNotMatch(viewI18n, /import\.defaultUpstream|import\.chooseUpstream/);
});

test("card actions wrap without squeezing button labels outside their bounds", () => {
  assert.match(kit, /action \? h\("div", \{ class: "card-action" \}, action\) : null/);
  assert.match(css, /\.card-head\s*\{[^}]*flex-wrap:\s*wrap/);
  assert.match(css, /\.card-title\s*\{[^}]*flex:\s*1 1 auto[^}]*overflow-wrap:\s*anywhere/);
  assert.match(css, /\.card-action\s*\{[^}]*flex:\s*0 0 auto/);
  assert.match(css, /\.button > span\s*\{[^}]*overflow:\s*hidden[^}]*text-overflow:\s*ellipsis/);
});

test("icon-only buttons remain circular at desktop and compact breakpoints", () => {
  assert.match(css, /\.icon-button\s*\{[^}]*aspect-ratio:\s*1/);
  assert.match(css, /\.icon-button\s*\{\s*width:\s*42px;\s*height:\s*42px;\s*min-width:\s*42px;\s*min-height:\s*42px;/);
});

test("modal content and actions cannot force horizontal overflow", () => {
  assert.match(css, /\.modal-title\s*\{[^}]*overflow-wrap:\s*anywhere/);
  assert.match(css, /\.modal-actions\s*\{[^}]*flex-wrap:\s*wrap/);
  assert.match(css, /\.notice\s*\{[^}]*overflow-wrap:\s*anywhere/);
});

const secureOnly = [
  { name: "crypto.randomUUID", pattern: /(?<!\?\.)\bcrypto\.randomUUID\s*\(/ },
  { name: "crypto.subtle", pattern: /(?<!\?\.)\bcrypto\.subtle\b/ },
  { name: "navigator.clipboard", pattern: /\bnavigator\.clipboard\s*\.\s*\w/ },
];

test("secure-context-only APIs are never called unguarded", () => {
  const offenders = [];
  for (const { relPath, source } of jsFiles) {
    for (const { name, pattern } of secureOnly) {
      for (const [index, line] of source.split("\n").entries()) {
        if (pattern.test(line) && !/\bif\s*\(\s*navigator\.clipboard\s*\)/.test(line)) {
          offenders.push(`${relPath}:${index + 1} → ${name}`);
        }
      }
    }
  }
  assert.deepEqual(offenders, []);
});

test("copyText falls back when the async clipboard is unavailable", () => {
  assert.match(overlay, /if\s*\(navigator\.clipboard\)/);
  assert.match(overlay, /document\.execCommand\("copy"\)/);
  assert.match(overlay, /finally\s*\{[\s\S]*?area\.remove\(\);[\s\S]*?active\?\.focus\?\.\(\)/);
});

test("field ids come from a document-local counter, not crypto", () => {
  assert.match(kit, /`f-\$\{\+\+fieldSeq\}`/);
});

test("select hover preserves the chevron background layer", () => {
  const match = css.match(/input:not\(\[type="checkbox"\]\):hover,\s*select:hover,\s*textarea:hover\s*\{([^}]*)\}/);
  assert.ok(match);
  assert.match(match[1], /\bbackground-color\s*:/);
  assert.doesNotMatch(match[1], /(^|;)\s*background\s*:/);
});

test("supported browsers receive the Luma select picker treatment", () => {
  assert.match(css, /@supports\s*\(appearance:\s*base-select\)/);
  assert.match(css, /::picker\(select\)/);
  assert.match(css, /select::picker-icon/);
  assert.match(css, /option::checkmark/);
});

test("the session table links to the error instead of stretching the row", () => {
  assert.doesNotMatch(overview, /text: session\.last_error/);
  assert.match(overview, /button\(errorSummary\(message\)/);
  assert.match(overview, /onClick: \(\) => showSessionError\(session\.channel_id, message, controlID\)/);
  assert.match(overview, /body: h\("code", \{ class: "code-block mono", text: message \}\)/);
  assert.match(overview, /copyButton\(message/);
});

test("closing the error dialog restores focus after the session table refreshes", () => {
  assert.match(overview, /control\.id = controlID/);
  assert.match(overview, /onClose: \(\) => document\.getElementById\(returnFocusID\)\?\.focus\(\)/);
});

test("no session cell wraps a single label across two lines", () => {
  for (const cell of [/class: "cell-link mono truncate"/, /class: "muted truncate", text: engineLabel/, /class: "mono muted truncate", text: session\.pack_mode/]) {
    assert.match(overview, cell);
  }
});

test("copying confirms on the button instead of behind the dialog", () => {
  assert.match(overlay, /export function copyButton/);
  assert.match(overlay, /copyText\(value, "", \{ announce: false \}\)/);
  assert.match(overlay, /control\.classList\.toggle\("is-copied", copied\)/);
  assert.match(overlay, /icon\(copied \? "check" : "circle-alert", 16\)/);
  assert.match(css, /\.button\.is-copied \{ color: var\(--success\)/);
  assert.match(overlay, /vt\(copied \? "common\.copied" : "common\.copyFailed"\)/);
  assert.match(css, /\.button\.is-copy-failed \{ color: var\(--danger\)/);
  assert.doesNotMatch(accessView, /button\(vt\("common\.copy"\)/);
  assert.doesNotMatch(apiTokensView, /button\(vt\("common\.copy"\)/);
  assert.match(accessView, /if \(!\(await copyText\(data\.playlist_url, vt\("access\.playlistCopied"\)\)\)\) return;/);
  assert.match(apiTokensView, /if \(await copyText\(token, vt\("apiToken\.copied"\)\)\) closeModal\(\);/);
});

test("the local demo server only listens on loopback", () => {
  assert.match(demo, /\.listen\(port, "127\.0\.0\.1",/);
});

test("auto refresh keeps the table where the operator scrolled it", () => {
  assert.match(overview, /const offset = sessionBody\.querySelector\("\.table-wrap"\)\?\.scrollLeft \|\| 0;/);
  assert.match(overview, /if \(offset\) sessionBody\.querySelector\("\.table-wrap"\)\.scrollLeft = offset;/);
});

test("every session error string is translated in all three locales", () => {
  for (const key of ["overview.error.title", "overview.error.description", "overview.error.view"]) {
    assert.equal([...i18n.matchAll(new RegExp(`"${key.replaceAll(".", "\\.")}":`, "g"))].length, 3);
  }
});

test("compact sidebar removes the status chip and centres every icon row", () => {
  const navItem = css.match(/\.nav-item\s*\{([^}]*)\}/);
  assert.ok(navItem);
  assert.match(navItem[1], /\bheight:\s*38px/);
  assert.match(css, /\.is-compact\s+\.instance\s*\{\s*display:\s*none;\s*\}/);
  assert.match(css, /\.is-compact\s+\.sidebar-head\s*\{[^}]*justify-content:\s*center/);
  assert.match(css, /\.is-compact\s+\.nav-item\s*\{[^}]*justify-content:\s*center[^}]*padding-inline:\s*0/);
});

test("compact sidebar keeps a stable icon inside a full-width toggle surface", () => {
  const compactToggle = css.match(/\.is-compact\s+\.sidebar-toggle\s*\{([^}]*)\}/);
  assert.ok(compactToggle);
  assert.match(compactToggle[1], /\bwidth:\s*100%/);
  assert.match(compactToggle[1], /\bmin-height:\s*36px/);
  assert.doesNotMatch(compactToggle[1], /\bmargin-inline-start:/);
  assert.match(compactToggle[1], /\bpadding:\s*0/);
  assert.match(compactToggle[1], /\bjustify-content:\s*center/);
  assert.match(app, /icon\("panel-left-close",\s*18\)[\s\S]*icon\("panel-left-open",\s*18\)/);
  assert.doesNotMatch(css, /\.is-compact\s+\.sidebar-toggle\s+\.icon\s*\{[^}]*transform:/);
});

test("resolvers card, channel resolver selector, selective M3U export, and startup diagnostics are wired", () => {
  assert.match(settings, /resolversCard\(ctx,\s*resolversData,\s*egressData\)/);
  assert.match(resolversView, /endpoints\.setDefaultKeyResolver/);
  assert.match(resolversView, /endpoints\.testResolver/);
  assert.match(detail, /resolver:\s*resolverSelect\.value/);
  assert.match(detail, /resolverSelect\.addEventListener\("change",\s*markProbeStale\)/);
  assert.match(channels, /endpoints\.exportM3U\(payload\)/);
  assert.match(overview, /session\.packager\?\.first_playable_ms/);
  assert.match(overview, /session\?\.failure_stage \|\| session\?\.failure_category/);
});

test("bulk run-mode switcher and single-file configuration backup/restore are wired across all three locales", () => {
  assert.match(channels, /endpoints\.setChannelsRunMode\(payload\)/);
  assert.match(channels, /openRunModeModal/);
  assert.match(settings, /backupCard\(ctx\)/);
  assert.match(settings, /endpoints\.exportBackup\(\)/);
  assert.match(settings, /endpoints\.restoreBackup\(/);
  for (const key of [
    "channels.bulkRunMode", "runMode.title", "runMode.target", "runMode.apply",
    "backup.title", "backup.export", "backup.restore", "backup.modeMerge", "backup.modeReplace", "backup.apply",
  ]) {
    assert.equal([...viewI18n.matchAll(new RegExp(`"${key.replaceAll(".", "\\.")}":`, "g"))].length, 3, `${key} must exist in all three locales`);
  }
});

test("textarea values are assigned as properties so stored headers round-trip", () => {
  const offenders = jsFiles
    .filter(({ source }) => /h\(\s*"textarea",\s*\{[^}]*\bvalue\s*:/.test(source))
    .map(({ relPath }) => relPath);
  assert.deepEqual(offenders, [], "h() sets value as an attribute, which a textarea ignores");
  assert.match(resolversView, /headersInput\.value = Object\.entries\(existing\?\.headers \|\| \{\}\)/);
  assert.match(detail, /headersInput\.value = Object\.entries\(channel\.headers \|\| \{\}\)/);
});

test("new resolvers default to a direct connection and report state, not a verb", () => {
  assert.match(resolversView, /select\("resolver_proxy",\s*proxyChoices,\s*existing\?\.proxy \|\| "direct"\)/);
  assert.match(resolversView, /text:\s*item\.proxy \|\| "direct"/);
  assert.match(resolversView, /badge\(vt\("state\.enabled"\),\s*"success"\)/);
  assert.doesNotMatch(resolversView, /input\("test_kids",\s*item\.key_url/);
  assert.match(resolversView, /!res\.source_tested && !res\.key_tested/);
});

test("validation failures surface the server explanation as supplementary detail", () => {
  assert.match(overlay, /export function toastError\(error, fallback = "", \{ serverDetail = false \} = \{\}\)/);
  for (const [source, fallback] of [
    [resolversView, "resolver.saveFailed"], [resolversView, "resolver.deleteFailed"], [resolversView, "resolver.defaultKeyFailed"],
    [egressView, "egress.applyFailed"], [settings, "backup.restoreFailed"],
  ]) {
    assert.match(source, new RegExp(`toastError\\(error, (vt|i18n\\.t)\\("${fallback.replaceAll(".", "\\.")}"\\), \\{ serverDetail: true \\}\\)`), fallback);
  }
  assert.match(settings, /apiErrorDetail\(error\)/);
});

test("a selective M3U export never sends an empty channel list", () => {
  assert.match(channels, /if \(!ids\.length\) \{\s*toast\(vt\("export\.emptySelection"\)[\s\S]*?return;\s*\}\s*payload = \{ channel_ids: ids \};/);
  assert.match(channels, /scopeSelect\.value === "all" \? "export\.securityNoticeAll" : "export\.securityNotice"/);
});

test("backup restore confirms replace deletions and explains conflicts, limits, and warnings", () => {
  assert.match(settings, /const MAX_BACKUP_FILE_BYTES = 32 \* 1024 \* 1024;/);
  assert.match(settings, /if \(file\.size > MAX_BACKUP_FILE_BYTES\)/);
  assert.match(settings, /if \(mode === "replace"\) \{\s*const accepted = await confirmReplace\(\);/);
  for (const section of ["channels", "resolvers", "proxies", "rules", "epg_sources"]) assert.match(settings, new RegExp(`deleted\\("${section}"\\)`));
  assert.match(settings, /error\?\.status === 409/);
  assert.match(settings, /error\?\.status === 413/);
  assert.match(settings, /restoreWarnings\(res\.warnings\)/);
  assert.match(settings, /res\.reload_errors/);
  for (const key of ["backup.replaceConfirmTitle", "backup.conflict", "backup.tooLarge", "backup.warningsTitle", "backup.reloadFailed", "backup.privacyNotice"]) {
    assert.equal([...viewI18n.matchAll(new RegExp(`"${key.replaceAll(".", "\\.")}":`, "g"))].length, 3, `${key} must exist in all three locales`);
  }
});

test("a failed lazy settings import can be retried and is reported", () => {
  assert.match(app, /\.catch\(\(error\) => \{\s*settingsViewPromise = null;\s*throw error;\s*\}\)/);
  assert.match(app, /toastError\(error, i18n\.t\("error\.pageLoadTitle"\)\)/);
  assert.doesNotMatch(app, /loadSettingsView\(\)\.then\(\(m\) => m\.open/);
});

test("view code leaves locale punctuation to translations", () => {
  const offenders = jsFiles
    .filter(({ relPath }) => relPath === "app.js" || relPath.startsWith("views/") || relPath.startsWith("ui/"))
    .filter(({ source }) => /[（）：；，。]/.test(source))
    .map(({ relPath }) => relPath);
  assert.deepEqual(offenders, []);
});

test("the demo fixture uses neutral channel names", () => {
  assert.doesNotMatch(demo, /tvb|cctv|bbc/i);
});
