import { state } from "../core/state.js";
import { $, formatTime, shortTime } from "../core/utils.js";

const RAIL_WIDTH = 720;
const RAIL_BASE_Y = 32;

function countdownText(next) {
  const diff = new Date(next).getTime() - Date.now();
  if (!Number.isFinite(diff) || diff <= 0) return "即将执行";
  const totalMinutes = Math.round(diff / 60000);
  const days = Math.floor(totalMinutes / 1440);
  const hours = Math.floor((totalMinutes % 1440) / 60);
  const minutes = totalMinutes % 60;
  const parts = [];
  if (days) parts.push(`${days} 天`);
  if (hours) parts.push(`${hours} 小时`);
  if (!days && minutes) parts.push(`${minutes} 分`);
  if (!parts.length) parts.push("1 分");
  return `距今 ${parts.join(" ")}`;
}

function minutesOfDay(value) {
  const match = /^(\d{2}):(\d{2})(?::\d{2})?$/.exec(String(value || ""));
  if (!match) return null;
  const hours = Number(match[1]);
  const minutes = Number(match[2]);
  if (hours > 23 || minutes > 59) return null;
  return hours * 60 + minutes;
}

function serverMinuteOfDay(serverTime) {
  if (!serverTime) return null;
  const date = new Date(serverTime);
  if (Number.isNaN(date.getTime())) return null;
  const timezone = (state.data && state.data.timezone) || "Asia/Shanghai";
  try {
    const parts = new Intl.DateTimeFormat("en-GB", {
      timeZone: timezone,
      hour: "2-digit",
      minute: "2-digit",
      hour12: false,
    }).formatToParts(date);
    const hour = Number((parts.find((item) => item.type === "hour") || {}).value);
    const minute = Number((parts.find((item) => item.type === "minute") || {}).value);
    if (!Number.isFinite(hour) || !Number.isFinite(minute)) return null;
    return (hour % 24) * 60 + minute;
  } catch (_) {
    return date.getHours() * 60 + date.getMinutes();
  }
}

// 24 小时刻度轨：整条轨道的唯一强调色只给定时点和当前时刻。
function renderRail(schedule, enabled) {
  const box = $("day-rail");
  if (!box) return;
  const xOf = (minute) => Math.max(4, Math.min(RAIL_WIDTH - 4, (minute / 1440) * RAIL_WIDTH));
  const parts = [`<line class="rail-base" x1="0" y1="${RAIL_BASE_Y}" x2="${RAIL_WIDTH}" y2="${RAIL_BASE_Y}"/>`];
  for (let hour = 0; hour <= 24; hour += 1) {
    const x = (hour / 24) * RAIL_WIDTH;
    const major = hour % 6 === 0;
    parts.push(
      `<line class="rail-tick${major ? " major" : ""}" x1="${x}" y1="${major ? 20 : 26}" x2="${x}" y2="${RAIL_BASE_Y}"/>`,
    );
    if (major) {
      const anchor = hour === 0 ? "start" : hour === 24 ? "end" : "middle";
      const labelX = hour === 0 ? 0 : hour === 24 ? RAIL_WIDTH : x;
      parts.push(
        `<text class="rail-label" x="${labelX}" y="54" text-anchor="${anchor}">${String(hour).padStart(2, "0")}</text>`,
      );
    }
  }
  if (enabled) {
    const scheduled = minutesOfDay(schedule.timeOfDay);
    if (scheduled !== null) {
      const x = xOf(scheduled);
      parts.push(`<line class="rail-marker" x1="${x}" y1="2" x2="${x}" y2="38"/>`);
      parts.push(`<circle class="rail-dot" cx="${x}" cy="${RAIL_BASE_Y}" r="4"/>`);
    }
    const nowMinute = serverMinuteOfDay(state.data.serverTime);
    if (nowMinute !== null) {
      const x = xOf(nowMinute);
      parts.push(`<line class="rail-now" x1="${x}" y1="14" x2="${x}" y2="${RAIL_BASE_Y}"/>`);
    }
  }
  box.classList.toggle("is-off", !enabled);
  box.innerHTML = `<svg viewBox="0 0 ${RAIL_WIDTH} 60" focusable="false">${parts.join("")}</svg>`;
}

export function renderStatus() {
  const data = state.data;
  if (!data) return;
  const progress = data.progress || {};
  const schedule = data.schedule || {};
  const scheduler = data.scheduler || {};
  const running = !!progress.running;
  const enabled = !!schedule.enabled;

  const runState = $("run-state");
  runState.classList.remove("running", "enabled", "off");
  if (running) {
    runState.textContent = "运行中";
    runState.classList.add("running");
  } else if (enabled) {
    runState.textContent = "已启用";
    runState.classList.add("enabled");
  } else {
    runState.textContent = "未启用";
    runState.classList.add("off");
  }

  const nextText = scheduler.nextRunText || "";
  const parts = nextText.split(" ");
  const datePart = parts.length > 1 ? parts[0] : "";
  const timePart = parts.length > 1 ? parts[1] : parts[0] || "";
  $("next-run").textContent = timePart ? timePart.slice(0, 5) : "—";

  const hints = [];
  if (datePart) hints.push(datePart);
  if (enabled && schedule.timeOfDay) hints.push(`每天 ${shortTime(schedule.timeOfDay)}`);
  if (enabled && scheduler.nextRun) hints.push(countdownText(scheduler.nextRun));
  $("next-run-hint").textContent = hints.join(" · ") || (enabled ? "等待调度" : "定时未启用");
  $("scheduler-message").textContent = scheduler.message || "";

  renderRail(schedule, enabled);

  const latest = (data.runs || [])[0] || null;
  $("last-result").textContent = (latest && latest.summary) || scheduler.lastResult || "暂无记录";

  const accounts = data.accounts || [];
  const results = (latest && latest.results) || [];
  const failed = results.filter((item) => !["success", "already_checked", "no_task"].includes(item.status)).length;
  $("stat-accounts").textContent = String(accounts.length);
  $("stat-result").textContent = results.length ? `${results.length - failed} 成功 / ${failed} 失败` : "—";
  $("stat-retry").textContent = `${schedule.maxRetries == null ? 0 : schedule.maxRetries} 次 · 间隔 ${
    schedule.retryIntervalMinutes == null ? 0 : schedule.retryIntervalMinutes
  } 分`;

  const wrap = $("progress-wrap");
  const bar = $("progress-bar");
  if (running) {
    wrap.hidden = false;
    const total = Math.max(1, Number(progress.total) || 0);
    const done = Math.min(Number(progress.done) || 0, total);
    bar.value = (done / total) * 100;
    const current = progress.current ? ` · ${progress.current}` : "";
    $("progress-text").textContent = `进行中 ${done}/${total}${current}`;
  } else {
    wrap.hidden = true;
    bar.value = 0;
  }
  $("run-btn").disabled = running;
}

export function renderMeta() {
  const data = state.data;
  if (!data) return;
  const timezone = data.timezone || "Asia/Shanghai";
  $("meta-time").textContent = `服务器时间 ${formatTime(data.serverTime)} · ${timezone}`;
}
