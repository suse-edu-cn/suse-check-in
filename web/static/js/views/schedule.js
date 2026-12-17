import { api } from "../core/api.js";
import { state, accountStatusTone, cleanStatus } from "../core/state.js";
import { $, esc, formatTime } from "../core/utils.js";
import { toast } from "../ui/feedback.js";

let reloadFn = async () => {};
let accountListSignature = "";
let summarySignature = null;
let saving = false;

function collectCheckedAccountIds() {
  return Array.from(document.querySelectorAll('#schedule-accounts input[type="checkbox"]:checked'))
    .map((input) => Number(input.value))
    .filter((id) => Number.isFinite(id) && id > 0);
}

export function scheduledAccountIds() {
  const schedule = (state.data && state.data.schedule) || {};
  return (schedule.accountIds || []).map(Number).filter((id) => Number.isFinite(id) && id > 0);
}

function onScheduleEdited() {
  state.scheduleDirty = true;
  $("schedule-dirty").hidden = false;
}

function renderScheduleAccounts(serverIds) {
  const accounts = (state.data && state.data.accounts) || [];
  const box = $("schedule-accounts");
  const signature = accounts.map((a) => `${a.id}:${a.name || ""}:${a.loginType || ""}`).join("|");
  const selected = state.scheduleDirty ? new Set(collectCheckedAccountIds()) : new Set(serverIds);

  if (!accounts.length) {
    box.innerHTML = '<p class="empty-line">先添加打卡账号</p>';
    accountListSignature = signature;
    return;
  }
  if (signature === accountListSignature) {
    if (!state.scheduleDirty) {
      for (const input of box.querySelectorAll('input[type="checkbox"]')) {
        input.checked = selected.has(Number(input.value));
      }
    }
    return;
  }
  accountListSignature = signature;
  box.innerHTML = accounts
    .map((account) => {
      const type = account.loginType === "wechat" ? '<span class="row-meta">扫码</span>' : "";
      return `<label class="check-item">
        <input type="checkbox" value="${esc(account.id)}" ${selected.has(account.id) ? "checked" : ""}>
        <span class="check-copy"><strong>${esc(account.name || account.studentId)}</strong><small>${esc(account.studentId)}</small></span>
        ${type}
      </label>`;
    })
    .join("");
}

function sessionText(account) {
  if (account.loginType === "wechat") return account.rememberValid ? "扫码会话有效" : "扫码会话已过期";
  return account.rememberValid ? "免密会话有效" : "需识别验证码";
}

function scheduleItemHTML(account) {
  const isWechat = account.loginType === "wechat";
  const tone = accountStatusTone(account.lastStatus);
  const status = account.lastStatus ? cleanStatus(account.lastStatus) : "尚未运行";
  const time = account.lastCheckinAt ? ` · ${formatTime(account.lastCheckinAt)}` : "";
  const typeText = isWechat ? "微信扫码" : "密码登录";
  const note = [account.campus || "未设置校区", typeText, sessionText(account)].filter(Boolean).join(" · ");
  return `<div class="schedule-item">
    <span class="punch ${tone}"></span>
    <div class="row-main">
      <div class="row-title">
        <strong>${esc(account.name || account.studentId)}</strong>
        <span class="row-meta mono">${esc(account.studentId)}</span>
      </div>
      <p class="row-note">${esc(note)}</p>
      <p class="row-status-text">${esc(status)}${time ? ` · ${esc(time)}` : ""}</p>
    </div>
  </div>`;
}

function renderScheduleCard(schedule) {
  const accounts = (state.data && state.data.accounts) || [];
  const chosen = new Set(schedule.accountIds || []);
  const rows = accounts.filter((account) => chosen.has(account.id));

  const badge = $("schedule-state");
  if (badge) {
    badge.textContent = schedule.enabled ? "已启用" : "未启用";
    badge.className = schedule.enabled ? "state-text on" : "state-text";
  }
  $("schedule-list-count").textContent = `${rows.length} 个`;

  const signature = [
    rows
      .map((a) => [a.id, a.name, a.studentId, a.campus, a.loginType, a.lastStatus, a.lastCheckinAt, a.rememberValid].join(":"))
      .join("|"),
    accounts.length,
  ].join("#");
  if (signature === summarySignature) return;
  summarySignature = signature;

  const box = $("schedule-list");
  if (!rows.length) {
    box.innerHTML = `<div class="empty-block">
      <p>${accounts.length ? "还没有勾选定时账号，点击“编辑定时”勾选需要自动打卡的账号" : "先添加打卡账号，再设置定时"}</p>
    </div>`;
    return;
  }
  box.innerHTML = rows.map(scheduleItemHTML).join("");
}

export function renderSchedule() {
  const schedule = (state.data && state.data.schedule) || {};
  renderScheduleCard(schedule);
  if (!$("schedule-dialog").open) return;
  if (!state.scheduleDirty) {
    $("schedule-enabled").checked = !!schedule.enabled;
    const timeInput = $("schedule-time");
    timeInput.value = schedule.timeOfDay || "07:00:00";
    if (!timeInput.value) timeInput.value = (schedule.timeOfDay || "07:00:00").slice(0, 5);
    $("schedule-retries").value = schedule.maxRetries == null ? 3 : schedule.maxRetries;
    $("schedule-interval").value = schedule.retryIntervalMinutes == null ? 5 : schedule.retryIntervalMinutes;
    $("schedule-dirty").hidden = true;
  }
  renderScheduleAccounts(schedule.accountIds || []);
}

function openScheduleDialog() {
  state.scheduleDirty = false;
  summarySignature = null;
  $("schedule-dialog").showModal();
  renderSchedule();
  $("schedule-time").focus();
}

function closeScheduleDialog() {
  // 浏览器的 close 事件是异步派发的，主动关闭时先把脏状态清掉，
  // 否则下次打开弹窗会残留“未保存”提示。
  state.scheduleDirty = false;
  $("schedule-dirty").hidden = true;
  $("schedule-dialog").close();
}

async function saveSchedule(event) {
  event.preventDefault();
  if (saving) return;
  const accountIds = collectCheckedAccountIds();
  const enabled = $("schedule-enabled").checked;
  const timeOfDay = $("schedule-time").value;
  const maxRetries = Number($("schedule-retries").value);
  const retryIntervalMinutes = Number($("schedule-interval").value);

  if (!timeOfDay) {
    toast("请填写执行时间", "bad");
    return;
  }
  if (!Number.isInteger(maxRetries) || maxRetries < 0 || maxRetries > 10) {
    toast("失败重试次数需在 0 到 10 之间", "bad");
    return;
  }
  if (!Number.isInteger(retryIntervalMinutes) || retryIntervalMinutes < 1 || retryIntervalMinutes > 60) {
    toast("重试间隔需在 1 到 60 分钟之间", "bad");
    return;
  }
  if (enabled && accountIds.length === 0) {
    toast("启用定时前请至少选择一个账号", "bad");
    return;
  }

  const saveButton = $("schedule-save");
  const originalText = saveButton.textContent;
  saving = true;
  saveButton.disabled = true;
  saveButton.textContent = "保存中…";
  try {
    await api("/api/schedule", {
      method: "PUT",
      body: { enabled, timeOfDay, accountIds, maxRetries, retryIntervalMinutes },
    });
    state.scheduleDirty = false;
    $("schedule-dirty").hidden = true;
    closeScheduleDialog();
    toast("定时设置已保存");
    await reloadFn();
  } catch (err) {
    toast(err.message, "bad");
  } finally {
    saving = false;
    saveButton.disabled = false;
    saveButton.textContent = originalText;
  }
}

export function initSchedule(options = {}) {
  reloadFn = options.reload || reloadFn;
  $("schedule-edit-btn").addEventListener("click", openScheduleDialog);
  $("schedule-cancel").addEventListener("click", closeScheduleDialog);
  $("schedule-close-x").addEventListener("click", closeScheduleDialog);
  $("schedule-form").addEventListener("input", onScheduleEdited);
  $("schedule-form").addEventListener("change", onScheduleEdited);
  $("schedule-form").addEventListener("submit", saveSchedule);
  $("schedule-dialog").addEventListener("close", () => {
    state.scheduleDirty = false;
    $("schedule-dirty").hidden = true;
  });
}
