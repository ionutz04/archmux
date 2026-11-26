// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Minimal API client. Contract: ../../api/openapi.yaml (run `npm run gen:api` for types).
// Unsafe methods carry X-Requested-With (Tailscale auth) and the CSRF token (ticket auth).
let csrfToken: string | undefined;
export function setCSRFToken(t: string | undefined) {
  csrfToken = t;
}

export async function api(method: string, path: string, body?: unknown): Promise<any> {
  const headers: Record<string, string> = { Accept: "application/json" };
  if (body !== undefined) headers["Content-Type"] = "application/json";
  if (method !== "GET") {
    headers["X-Requested-With"] = "archmox";
    if (csrfToken) headers["CSRFPreventionToken"] = csrfToken;
  }
  const r = await fetch(`/api/v1${path}`, {
    method,
    headers,
    credentials: "same-origin",
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  if (r.status === 204) return null;
  const data = await r.json().catch(() => null);
  if (!r.ok) throw new Error(data?.detail ?? r.statusText);
  return data;
}
