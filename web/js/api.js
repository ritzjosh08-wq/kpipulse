// API client: JSON over fetch with the bearer token, and errors that
// carry the server's error code and request ID.

const TOKEN_KEY = "kp.token";

export function getToken() {
  try { return localStorage.getItem(TOKEN_KEY) || ""; } catch { return ""; }
}

export function setToken(t) {
  try { t ? localStorage.setItem(TOKEN_KEY, t) : localStorage.removeItem(TOKEN_KEY); } catch { /* storage disabled */ }
}

/** ApiError is a failed request: HTTP status, error code, message, request ID. */
export class ApiError extends Error {
  constructor(status, code, message, requestId) {
    super(message);
    this.name = "ApiError";
    this.status = status;
    this.code = code;
    this.requestId = requestId || "";
  }
}

/**
 * api performs a request and decodes JSON. The server reports errors as
 * {"error":{"code","message"},"request_id"}; network failures become
 * ApiError with status 0.
 */
export async function api(path, { method = "GET", body, signal } = {}) {
  const headers = { Accept: "application/json" };
  const token = getToken();
  if (token) headers.Authorization = "Bearer " + token;
  if (body !== undefined) headers["Content-Type"] = "application/json";
  let res;
  try {
    res = await fetch(path, { method, headers, body: body === undefined ? undefined : JSON.stringify(body), signal });
  } catch (err) {
    if (err.name === "AbortError") throw err;
    throw new ApiError(0, "network", "Could not reach the server. Check that kpipulse is running.", "");
  }
  const requestId = res.headers.get("X-Request-ID") || "";
  if (!res.ok) {
    let payload = null;
    try { payload = await res.json(); } catch { /* not JSON */ }
    const e = payload && payload.error;
    const code = (e && e.code) || "http_" + res.status;
    const message = (e && e.message) || (typeof e === "string" ? e : res.statusText || "Request failed");
    throw new ApiError(res.status, code, message, (payload && payload.request_id) || requestId);
  }
  if (res.status === 204) return null;
  return res.json();
}

/** streamURL is the SSE endpoint (EventSource cannot send headers). */
export function streamURL(lastId) {
  const q = new URLSearchParams();
  const token = getToken();
  if (token) q.set("access_token", token);
  if (lastId) q.set("last_event_id", String(lastId));
  const s = q.toString();
  return "/api/stream" + (s ? "?" + s : "");
}
