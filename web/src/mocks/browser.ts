// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { setupWorker } from "msw/browser";
import { handlers } from "./handlers";
import { mockConfig, resetDB } from "./db";

/**
 * Starts MSW in the browser (mock mode). `?auth=none` shows the PAM login
 * form; `?scenario=fresh` starts from a freshly installed node (see db.ts).
 */
export async function startMockWorker() {
  const search = new URLSearchParams(location.search);
  const auth = search.get("auth");
  if (auth === "none" || auth === "unmapped") mockConfig.auth = auth;
  const scenario = search.get("scenario") ?? sessionStorageGet("archmox.mock.scenario");
  if (scenario === "fresh" || scenario === "rich") {
    sessionStorageSet("archmox.mock.scenario", scenario); // survives in-app reloads
    resetDB(scenario);
  }
  const worker = setupWorker(...handlers);
  await worker.start({ onUnhandledRequest: "bypass", quiet: true });
  // Expose the fake DB for manual poking in devtools / Playwright.
  const mod = await import("./db");
  (window as unknown as { __archmoxMock: unknown }).__archmoxMock = mod;
}

function sessionStorageGet(k: string): string | null {
  try {
    return sessionStorage.getItem(k);
  } catch {
    return null;
  }
}

function sessionStorageSet(k: string, v: string) {
  try {
    sessionStorage.setItem(k, v);
  } catch {
    /* unavailable */
  }
}
