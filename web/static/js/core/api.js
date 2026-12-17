import { clearSession } from "./session.js";

class ApiError extends Error {
  constructor(message, status = 0) {
    super(message);
    this.name = "ApiError";
    this.status = status;
  }
}

let sessionExpiredHandler = null;

export function setSessionExpiredHandler(handler) {
  sessionExpiredHandler = handler;
}

export async function readJSON(res) {
  const text = await res.text();
  if (!text) return null;
  try {
    return JSON.parse(text);
  } catch (_) {
    return null;
  }
}

function expireSession() {
  clearSession();
  if (sessionExpiredHandler) sessionExpiredHandler();
}

export async function rawRequest(path, options = {}) {
  const headers = { ...(options.headers || {}) };
  const opts = {
    method: options.method || "GET",
    headers,
    credentials: "same-origin",
  };
  if (options.body !== undefined) {
    headers["Content-Type"] = "application/json";
    opts.body = typeof options.body === "string" ? options.body : JSON.stringify(options.body);
  }
  return fetch(path, opts);
}

export async function api(path, options = {}) {
  const res = await rawRequest(path, options);
  const data = await readJSON(res);
  if (!res.ok) {
    if (res.status === 401) expireSession();
    throw new ApiError((data && data.error) || `请求失败（HTTP ${res.status}）`, res.status);
  }
  return data;
}
