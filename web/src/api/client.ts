// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Typed API client. Contract: ../../api/openapi.yaml (`npm run gen:api` regenerates schema.d.ts).
//
// CSRF (ARCHITECTURE §8.3): every unsafe request carries `X-Requested-With: archmox`
// (needed for Tailscale auth) and, when we logged in with a ticket, the
// `CSRFPreventionToken` returned by POST /access/ticket.
import createFetchClient, { type Middleware } from "openapi-fetch";
import createQueryClient from "openapi-react-query";
import type { paths } from "./schema";

export const API_BASE = "/api/v1";
const CSRF_KEY = "archmox.csrf";
const SAFE_METHODS = new Set(["GET", "HEAD", "OPTIONS"]);

let csrfToken: string | undefined = readStoredCSRF();

function readStoredCSRF(): string | undefined {
  try {
    return globalThis.localStorage?.getItem(CSRF_KEY) ?? undefined;
  } catch {
    return undefined;
  }
}

export function getCSRFToken(): string | undefined {
  return csrfToken;
}

export function setCSRFToken(t: string | undefined) {
  csrfToken = t;
  try {
    if (t) localStorage.setItem(CSRF_KEY, t);
    else localStorage.removeItem(CSRF_KEY);
  } catch {
    /* storage unavailable: keep it in memory only */
  }
}

/** Headers every unsafe request must carry (also used by the XHR upload path). */
export function unsafeHeaders(): Record<string, string> {
  const h: Record<string, string> = { "X-Requested-With": "archmox" };
  if (csrfToken) h["CSRFPreventionToken"] = csrfToken;
  return h;
}

/** Error thrown for every non-2xx response (body: application/problem+json). */
export class ApiError extends Error {
  readonly status: number;
  readonly code: string;
  readonly fields?: Record<string, string>;
  constructor(status: number, code: string, detail: string, fields?: Record<string, string>) {
    super(detail || code || `HTTP ${status}`);
    this.name = "ApiError";
    this.status = status;
    this.code = code;
    this.fields = fields;
  }
}

export async function toApiError(response: Response): Promise<ApiError> {
  let body: { code?: string; detail?: string; fields?: Record<string, string> } | undefined;
  try {
    body = await response.clone().json();
  } catch {
    body = undefined;
  }
  return new ApiError(
    response.status,
    body?.code ?? (response.status === 401 ? "unauthorized" : "http_error"),
    body?.detail ?? response.statusText,
    body?.fields,
  );
}

type UnauthorizedListener = () => void;
const unauthorizedListeners = new Set<UnauthorizedListener>();
/** Called when any request gets 401 (session expired): the auth layer shows the login form. */
export function onUnauthorized(fn: UnauthorizedListener): () => void {
  unauthorizedListeners.add(fn);
  return () => unauthorizedListeners.delete(fn);
}

const middleware: Middleware = {
  onRequest({ request }) {
    if (!SAFE_METHODS.has(request.method)) {
      for (const [k, v] of Object.entries(unsafeHeaders())) request.headers.set(k, v);
    }
    return request;
  },
  async onResponse({ request, response }) {
    if (response.ok) return response;
    const err = await toApiError(response);
    const isLogin = request.url.endsWith("/access/ticket") || request.url.endsWith("/access/me");
    if (response.status === 401 && !isLogin) unauthorizedListeners.forEach((fn) => fn());
    throw err;
  },
};

function baseUrl(): string {
  // In the browser a relative base works; under Node (tests) fetch needs an absolute URL.
  const origin = globalThis.location?.origin;
  return origin && origin !== "null" ? `${origin}${API_BASE}` : `http://localhost${API_BASE}`;
}

export const fetchClient = createFetchClient<paths>({
  baseUrl: baseUrl(),
  credentials: "same-origin",
  // Resolve fetch at call time so test spies / MSW interceptors installed later apply.
  fetch: (input: Request) => globalThis.fetch(input),
});
fetchClient.use(middleware);

/** React Query bindings: $api.useQuery("get", "/path", init), $api.useMutation("post", "/path"). */
export const $api = createQueryClient(fetchClient);

/** WebSocket URL for console endpoints (same origin, ws/wss). */
export function wsURL(path: string): string {
  const loc = globalThis.location;
  const proto = loc?.protocol === "https:" ? "wss:" : "ws:";
  const p = path.startsWith(API_BASE) ? path : `${API_BASE}${path}`;
  return `${proto}//${loc?.host ?? "localhost"}${p}`;
}
