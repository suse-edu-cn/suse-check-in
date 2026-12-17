const STORAGE_KEYS = {
  user: "suse_checkin_user",
};

export const auth = {
  user: null,
  ready: false,
};

function storageGet(key) {
  try {
    return window.localStorage.getItem(key) || "";
  } catch (_) {
    return "";
  }
}

function storageSet(key, value) {
  try {
    window.localStorage.setItem(key, value);
  } catch (_) {
    /* 仅保留内存会话 */
  }
}

function storageRemove(key) {
  try {
    window.localStorage.removeItem(key);
  } catch (_) {
    /* ignore */
  }
}

export function loadSession() {
  const cachedUser = storageGet(STORAGE_KEYS.user);
  if (cachedUser) {
    try {
      auth.user = JSON.parse(cachedUser);
    } catch (_) {
      auth.user = null;
    }
  }
}

export function saveUser(user) {
  auth.user = user || null;
  if (user) storageSet(STORAGE_KEYS.user, JSON.stringify(user));
  else storageRemove(STORAGE_KEYS.user);
}

export function clearSession() {
  auth.user = null;
  auth.ready = false;
  storageRemove(STORAGE_KEYS.user);
}
