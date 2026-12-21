import { i18n } from "./i18n.js";

export const uiCopyZhHans = {
  "error.code.invalid_request": "请求参数有误", "error.code.unauthorized": "登录状态已失效，请重新登录",
  "error.code.forbidden": "没有执行该操作的权限", "error.code.not_found": "目标不存在或已被删除",
  "error.code.conflict": "数据已被其他会话修改，请刷新后重试", "error.code.upstream_error": "上游服务器返回了错误",
  "error.code.unavailable": "服务暂时不可用，请稍后重试", "error.code.internal": "服务器内部错误",
  "error.code.too_many_requests": "操作过于频繁，请稍后再试", "error.code.not_ready": "服务尚未就绪，请稍后重试",
  "error.code.http_error": "网络请求失败", "error.withDetail": "{summary}：{detail}",
  "common.cancel": "取消", "common.close": "关闭", "common.copy": "复制", "common.copied": "已复制",
  "common.copyFailed": "复制失败", "common.copyDenied": "浏览器拒绝了剪贴板访问，请手动复制。",
  "common.actionFailed": "操作失败", "common.never": "从未", "common.use": "使用", "common.delete": "删除",
  "common.enable": "启用", "common.disable": "停用", "common.unknown": "未知", "common.listSeparator": "、", "common.records": "{count} 个记录",
  "common.channels": "{count} 个频道", "common.duration.days": "{days} 天 {hours} 小时",
  "common.duration.hours": "{hours} 小时 {minutes} 分", "common.duration.minutes": "{minutes} 分 {seconds} 秒",
  "common.duration.seconds": "{seconds} 秒", "state.running": "运行中", "state.starting": "正在启动",
  "state.restarting": "正在重启", "state.failed": "失败", "state.enabled": "已启用", "state.disabled": "已停用", "state.idle": "待机",
  "run.prewarm": "启动时预热", "run.persistent": "始终运行", "run.ondemand": "有观众时启动",
  "channels.noSource": "未设置节目源",
  "overlay.confirmInput": "输入确认内容", "overlay.confirmLabel": "输入 {value} 以确认",
};

export const uiCopyZhHant = {
  ...uiCopyZhHans,
  "error.code.invalid_request": "請求參數有誤", "error.code.unauthorized": "登入狀態已失效，請重新登入",
  "error.code.forbidden": "沒有執行該操作的權限", "error.code.not_found": "目標不存在或已被刪除",
  "error.code.conflict": "資料已被其他工作階段修改，請重新整理後再試", "error.code.upstream_error": "上游伺服器回應錯誤",
  "error.code.unavailable": "服務暫時無法使用，請稍後再試", "error.code.internal": "伺服器內部錯誤",
  "error.code.too_many_requests": "操作過於頻繁，請稍後再試", "error.code.not_ready": "服務尚未就緒，請稍後再試",
  "error.code.http_error": "網路請求失敗", "error.withDetail": "{summary}：{detail}",
  "common.close": "關閉", "common.copy": "複製", "common.copied": "已複製", "common.copyFailed": "複製失敗",
  "common.copyDenied": "瀏覽器拒絕存取剪貼簿，請手動複製。", "common.actionFailed": "操作失敗", "common.never": "從未",
  "common.use": "使用", "common.delete": "刪除", "common.enable": "啟用", "common.disable": "停用", "common.listSeparator": "、", "common.records": "{count} 筆記錄",
  "common.channels": "{count} 個頻道", "common.duration.days": "{days} 天 {hours} 小時", "common.duration.hours": "{hours} 小時 {minutes} 分鐘",
  "common.duration.minutes": "{minutes} 分鐘 {seconds} 秒", "state.running": "執行中", "state.starting": "正在啟動", "state.restarting": "正在重新啟動",
  "state.failed": "失敗", "state.enabled": "已啟用", "state.disabled": "已停用", "state.idle": "待命", "run.prewarm": "啟動時預熱", "run.persistent": "持續執行", "run.ondemand": "有觀眾時啟動",
  "channels.noSource": "尚未設定節目來源",
  "overlay.confirmInput": "輸入確認內容", "overlay.confirmLabel": "輸入 {value} 以確認",
};

export const uiCopyEn = {
  "error.code.invalid_request": "The request was not valid", "error.code.unauthorized": "The session has expired. Sign in again",
  "error.code.forbidden": "This account cannot perform that action", "error.code.not_found": "The target no longer exists",
  "error.code.conflict": "Another session changed this data. Reload and try again", "error.code.upstream_error": "The upstream server returned an error",
  "error.code.unavailable": "The service is temporarily unavailable. Try again shortly", "error.code.internal": "The server hit an internal error",
  "error.code.too_many_requests": "Too many attempts. Try again shortly", "error.code.not_ready": "The service is not ready yet. Try again shortly",
  "error.code.http_error": "The request could not be completed", "error.withDetail": "{summary}: {detail}",
  "common.cancel": "Cancel", "common.close": "Close", "common.copy": "Copy", "common.copied": "Copied", "common.copyFailed": "Could Not Copy",
  "common.copyDenied": "Clipboard access was denied. Copy the value manually.", "common.actionFailed": "Action Failed", "common.never": "Never",
  "common.use": "Use", "common.delete": "Delete", "common.enable": "Enable", "common.disable": "Disable", "common.unknown": "Unknown", "common.listSeparator": ", ",
  "common.records": "{count} records", "common.channels": "{count} channels", "common.duration.days": "{days}d {hours}h",
  "common.duration.hours": "{hours}h {minutes}m", "common.duration.minutes": "{minutes}m {seconds}s", "common.duration.seconds": "{seconds}s",
  "state.running": "Running", "state.starting": "Starting", "state.restarting": "Restarting", "state.failed": "Failed", "state.enabled": "Enabled", "state.disabled": "Disabled", "state.idle": "Idle",
  "run.prewarm": "Prewarm at startup", "run.persistent": "Always running", "run.ondemand": "Start when viewed",
  "channels.noSource": "No stream source configured",
  "overlay.confirmInput": "Enter confirmation text", "overlay.confirmLabel": "Enter {value} to confirm",
};

const uiMessages = { "zh-Hans": uiCopyZhHans, "zh-Hant": uiCopyZhHant, en: uiCopyEn };

export function vt(key, values) {
  const template = uiMessages[i18n.locale]?.[key] ?? uiCopyZhHans[key] ?? key;
  if (!values || !template.includes("{")) return template;
  return template.replace(/\{([A-Za-z0-9_]+)\}/g, (match, name) => (name in values ? String(values[name]) : match));
}

export function apiErrorMessage(error) {
  if (!error?.code) return error?.message || "";
  const key = `error.code.${error.code}`;
  const message = vt(key);
  return message === key ? error.message || "" : message;
}

export function apiErrorDetail(error) {
  const summary = apiErrorMessage(error);
  const server = error?.code === "invalid_request" ? String(error?.message || "").trim() : "";
  if (!server || server === summary) return summary;
  return summary ? vt("error.withDetail", { summary, detail: server }) : server;
}

export function viewLocale() {
  return i18n.locale;
}
