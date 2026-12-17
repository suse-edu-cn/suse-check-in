import { rawRequest, readJSON, setSessionExpiredHandler } from "../core/api.js";
import { auth, clearSession, loadSession, saveUser } from "../core/session.js";
import { state } from "../core/state.js";
import { $, initialOf } from "../core/utils.js";
import { closeAllMenus } from "../ui/menus.js";

const AUTH_ERROR_MESSAGES = {
  denied: "已取消 OAA 授权",
  state_invalid: "登录请求已过期或校验失败，请重新登录",
  code_missing: "OAA 未返回授权码，请重试",
  exchange_failed: "OAA 授权码换取登录状态失败，请重试",
  token_invalid: "OAA 返回的身份凭证校验失败，请重试",
  profile_invalid: "无法识别 OAA 账号信息，请重试",
  userinfo_failed: "读取 OAA 账号资料失败，请重试",
  session_failed: "创建登录会话失败，请重试",
  provider_error: "OAA 授权服务返回错误，请稍后重试",
};

let onAuthenticated = async () => {};

function resetClientState() {
  state.data = null;
  state.scheduleDirty = false;
  state.accountSignature = null;
  state.accountsSignature = null;
  state.runsSignature = null;
}

function closeDialogs() {
  for (const id of ["account-dialog", "sample-dialog"]) {
    const dialog = $(id);
    if (dialog && dialog.open) dialog.close();
  }
}

function consumeAuthError() {
  const url = new URL(window.location.href);
  const code = url.searchParams.get("auth_error");
  if (!code) return "";
  url.searchParams.delete("auth_error");
  window.history.replaceState(null, "", url.pathname + url.search + url.hash);
  return AUTH_ERROR_MESSAGES[code] || "OAA 登录失败，请重试";
}

function showLogin(message) {
  auth.ready = false;
  resetClientState();
  closeAllMenus();
  closeDialogs();
  $("boot").hidden = true;
  $("app").hidden = true;
  $("login-screen").hidden = false;
  const error = $("login-error");
  error.textContent = message || "";
  error.hidden = !message;
}

function showApp() {
  auth.ready = true;
  $("boot").hidden = true;
  $("login-screen").hidden = true;
  $("app").hidden = false;
  renderUser();
}

function renderUser() {
  const user = auth.user;
  const name = (user && (user.name || user.username || user.student_id)) || "OAA 用户";
  const subtitle = (user && (user.role || user.student_id)) || "已登录";
  $("user-avatar").textContent = initialOf(name);
  $("user-name").textContent = name;
  $("user-role").textContent = subtitle;
  $("user-menu-name").textContent = name;
  const sub = [user && user.student_id, user && user.department, user && user.email].filter(Boolean).join(" · ");
  $("user-menu-sub").textContent = sub || "SUSE OAA";
  const trigger = $("user-menu-btn");
  trigger.title = sub ? `${name} · ${sub}` : name;
}

function logout() {
  clearSession();
  resetClientState();
  closeAllMenus();
  showLogin("已退出登录");
  // 服务端删除会话行并清 Cookie
  void fetch("/api/auth/logout", { method: "POST", credentials: "same-origin" })
    .then((res) => res.text())
    .catch(() => {
      /* 本地会话已清除 */
    });
}

async function boot() {
  loadSession();
  const authError = consumeAuthError();
  renderUser();

  // OIDC 授权码登录留下的服务端会话 Cookie
  try {
    const res = await rawRequest("/api/auth/me");
    const me = await readJSON(res);
    if (res.ok && me && me.user) {
      saveUser(me.user);
      showApp();
      await onAuthenticated();
      return;
    }
  } catch (_) {
    /* 未登录 */
  }
  showLogin(authError);
}

export function initAuth(options = {}) {
  onAuthenticated = options.onAuthenticated || onAuthenticated;
  setSessionExpiredHandler(() => {
    showLogin("登录已过期，请重新登录");
  });
  $("logout-btn").addEventListener("click", logout);
  boot();
}
