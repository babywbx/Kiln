import assert from "node:assert/strict";
import test from "node:test";

import { LOCALE_OPTIONS, createI18n, i18n, localeLabel, messageKeys, resolveLocale } from "../modules/httpserver/admin/assets/core/i18n.js";
import { viewMessageKeys, vt } from "../modules/httpserver/admin/assets/core/view-i18n.js";
import { createMemoryStorage, readAsset } from "./helpers/admin-test-harness.mjs";

const LOCALES = ["zh-Hans", "zh-Hant", "en"];

const TRANSLATION_KEYS = [
  "meta.loginTitle", "shared.skipToContent", "login.language", "login.eyebrow", "login.title",
  "login.description", "login.username", "login.password", "login.remember", "login.submit",
  "login.submitting", "login.error.usernameRequired", "login.error.passwordRequired",
  "login.error.invalidCredentials", "login.error.adminRequired", "login.error.rateLimited",
  "login.error.invalidRequest", "login.error.accessDenied", "login.error.serviceUnavailable",
  "login.error.serverError", "login.error.networkError", "login.error.unknown",
];

test("resolveLocale prefers saved locale and normalizes browser language tags", () => {
  assert.equal(resolveLocale("en", ["zh-TW"]), "en");
  assert.equal(resolveLocale("", ["zh-CN"]), "zh-Hans");
  assert.equal(resolveLocale("", ["zh-SG"]), "zh-Hans");
  assert.equal(resolveLocale("", ["zh-TW"]), "zh-Hant");
  assert.equal(resolveLocale("", ["zh-HK"]), "zh-Hant");
  assert.equal(resolveLocale("", ["zh-MO"]), "zh-Hant");
  assert.equal(resolveLocale("", ["en-US"]), "en");
  assert.equal(resolveLocale("fr", ["fr-FR", "zh-Hant"]), "zh-Hant");
  assert.equal(resolveLocale("fr", ["de-DE"]), "zh-Hans");
});

test("all supported locales provide every login translation", () => {
  const instance = createI18n({ storage: createMemoryStorage(), languages: [] });
  assert.deepEqual(LOCALE_OPTIONS.map(({ value }) => value), ["zh-Hans", "zh-Hant", "en"]);
  for (const { value } of LOCALE_OPTIONS) {
    instance.setLocale(value);
    for (const key of TRANSLATION_KEYS) assert.notEqual(instance.t(key), key, `${value} is missing ${key}`);
  }
});

test("all supported locales provide the same console translation keys", () => {
  const expected = messageKeys("zh-Hans");
  assert.ok(expected.includes("shell.accountSettings"));
  assert.ok(expected.includes("account.error.passwordMismatch"));
  assert.ok(expected.includes("settings.runtimeTitle"));
  for (const { value } of LOCALE_OPTIONS) assert.deepEqual(messageKeys(value), expected, `${value} translation keys differ`);
});

test("console translations interpolate values and expose locale autonyms", () => {
  const instance = createI18n({ storage: createMemoryStorage(), languages: [] });
  instance.setLocale("en");
  assert.equal(instance.t("shell.activeSessions", { count: 3 }), "3 active sessions");
  assert.equal(instance.t("meta.consoleTitle", { page: "Overview" }), "Overview · Kiln");
  assert.equal(localeLabel("zh-TW"), "繁體中文");
  assert.equal(localeLabel("en-US"), "English");
});

test("createI18n remembers an explicit locale selection", () => {
  const storage = createMemoryStorage();
  const instance = createI18n({ storage, languages: ["en-US"] });
  assert.equal(instance.locale, "en");
  instance.setLocale("zh-Hant");
  assert.equal(createI18n({ storage, languages: ["en-US"] }).locale, "zh-Hant");
});

test("createI18n tolerates storage access failures", () => {
  const storage = {
    getItem() { throw new DOMException("Blocked", "SecurityError"); },
    setItem() { throw new DOMException("Blocked", "SecurityError"); },
  };
  const instance = createI18n({ storage, languages: ["en-US"] });
  assert.equal(instance.locale, "en");
  assert.equal(instance.setLocale("zh-Hant"), "zh-Hant");
});

test("view translations expose the same keys in every supported locale", () => {
  const expected = viewMessageKeys("zh-Hans");
  assert.ok(expected.includes("channels.title"));
  assert.ok(expected.includes("channel.invalidSource"));
  assert.ok(expected.includes("access.revokeWarning"));
  for (const locale of LOCALES) assert.deepEqual(viewMessageKeys(locale), expected, `${locale} view keys differ`);
});

test("every view key resolves without falling back to the key itself", () => {
  const previous = i18n.locale;
  try {
    for (const locale of LOCALES) {
      i18n.setLocale(locale);
      for (const key of viewMessageKeys(locale)) assert.notEqual(vt(key), key, `${locale} is missing ${key}`);
    }
  } finally {
    i18n.setLocale(previous);
  }
});

test("Traditional Chinese keeps critical channel labels fully localized", () => {
  const previous = i18n.locale;
  try {
    i18n.setLocale("zh-Hant");
    assert.equal(vt("channels.header.status"), "狀態");
    assert.match(vt("import.contentPlaceholder"), /頻道名稱/);
    assert.equal(vt("channel.packagerFFmpeg"), "僅 ffmpeg");
    assert.equal(vt("common.listSeparator"), "、");
  } finally {
    i18n.setLocale(previous);
  }
});

test("view translations interpolate values for each locale", () => {
  const previous = i18n.locale;
  try {
    const expected = { "zh-Hans": "3 个频道", "zh-Hant": "3 個頻道", en: "3 channels" };
    for (const locale of LOCALES) {
      i18n.setLocale(locale);
      assert.equal(vt("common.channels", { count: 3 }), expected[locale]);
    }
  } finally {
    i18n.setLocale(previous);
  }
});

test("guide source labels stay compact and channel examples stay neutral", () => {
  const previous = i18n.locale;
  const automatic = { "zh-Hans": "自动", "zh-Hant": "自動", en: "Auto" };
  const placeholders = { "zh-Hans": "频道名称", "zh-Hant": "頻道名稱", en: "Channel name" };
  const guideSources = { "zh-Hans": "节目单源", "zh-Hant": "節目表來源", en: "Guide source" };
  const broadcasterName = /CCTV|TVBS?|BBC/i;
  try {
    for (const locale of LOCALES) {
      i18n.setLocale(locale);
      assert.equal(vt("channel.epgAny"), automatic[locale]);
      assert.equal(vt("channel.epgNamePlaceholder"), placeholders[locale]);
      assert.equal(vt("channel.epgSource"), guideSources[locale]);
      assert.doesNotMatch(vt("channel.epgNamePlaceholder"), broadcasterName);
      assert.doesNotMatch(i18n.t("epg.preset.hongKongDescription"), broadcasterName);
      assert.doesNotMatch(i18n.t("epg.preset.taiwanDescription"), broadcasterName);
    }
  } finally {
    i18n.setLocale(previous);
  }
});

test("admin terminology stays precise and consistent across locales", () => {
  const previous = i18n.locale;
  const expected = {
    "zh-Hans": { streamSource: "节目源", guideSource: "节目单源", revoke: "吊销", clientAddress: "客户端地址", connectionTest: "连接测试", guideSourceID: "节目单源 ID", channelID: "频道 ID" },
    "zh-Hant": { streamSource: "節目來源", guideSource: "節目表來源", revoke: "撤銷", clientAddress: "用戶端位址", connectionTest: "連線測試", guideSourceID: "節目表來源 ID", channelID: "頻道 ID" },
    en: { streamSource: "Stream source", guideSource: "Guide source", revoke: "Revoke", clientAddress: "Client Address", connectionTest: "Connection Test", guideSourceID: "Guide Source ID", channelID: "Channel ID" },
  };
  try {
    for (const locale of LOCALES) {
      i18n.setLocale(locale);
      const terms = expected[locale];
      assert.equal(vt("channel.source"), terms.streamSource);
      assert.equal(vt("channel.epgSource"), terms.guideSource);
      assert.equal(vt("access.revokeAction"), terms.revoke);
      assert.equal(vt("access.remote"), terms.clientAddress);
      assert.equal(i18n.t("egress.test.title"), terms.connectionTest);
      assert.equal(i18n.t("epg.form.id"), terms.guideSourceID);
      assert.equal(i18n.t("egress.ruleKind.channelId"), terms.channelID);
    }
  } finally {
    i18n.setLocale(previous);
  }
});

test("admin copy does not reintroduce retired or misleading terms", async () => {
  const previous = i18n.locale;
  const forbidden = /限定节目单源|來源伺服器|来源服务器|Programme Source|Test & Apply|测试并应用|測試並套用|停用访问密钥|停用存取金鑰|Source Address|CCTV|TVBS?|BBC/i;
  try {
    for (const locale of LOCALES) {
      i18n.setLocale(locale);
      for (const key of messageKeys(locale)) assert.doesNotMatch(i18n.t(key), forbidden, `${locale} core copy: ${key}`);
      for (const key of viewMessageKeys(locale)) assert.doesNotMatch(vt(key), forbidden, `${locale} view copy: ${key}`);
    }
  } finally {
    i18n.setLocale(previous);
  }
  for (const relPath of ["core/api.js", "core/router.js"]) {
    assert.doesNotMatch(await readAsset(relPath), /[\u3400-\u9fff]/, `${relPath} contains hard-coded Chinese UI copy`);
  }
});

test("validation errors keep the localized summary and add the server explanation", async () => {
  const { apiErrorDetail } = await import("../modules/httpserver/admin/assets/core/ui-copy.js");
  const previous = i18n.locale;
  try {
    i18n.setLocale("en");
    const invalid = { code: "invalid_request", message: 'channel "a": resolver "r" is disabled' };
    assert.equal(apiErrorDetail(invalid), 'The request was not valid: channel "a": resolver "r" is disabled');
    i18n.setLocale("zh-Hans");
    assert.equal(apiErrorDetail(invalid), '请求参数有误：channel "a": resolver "r" is disabled');
    assert.equal(apiErrorDetail({ code: "conflict", message: "resolver was updated elsewhere" }), vt("error.code.conflict"));
    assert.equal(apiErrorDetail({ message: "network down" }), "network down");
  } finally {
    i18n.setLocale(previous);
  }
});

test("resolver and run-mode copy stays factual in every locale", () => {
  const previous = i18n.locale;
  try {
    for (const locale of LOCALES) {
      i18n.setLocale(locale);
      assert.match(vt("resolver.idHint"), /default/);
      assert.match(vt("resolver.idHint"), /test/);
      assert.doesNotMatch(vt("runMode.hintPersistent"), /零等待|instant/i);
      assert.match(vt("state.enabled"), /已启用|已啟用|Enabled/);
    }
  } finally {
    i18n.setLocale(previous);
  }
});
