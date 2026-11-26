// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { setupWorker } from "msw/browser";
import { handlers } from "./handlers";
import { mockConfig } from "./db";

/** Starts MSW in the browser (mock mode). `?auth=none` shows the PAM login form. */
export async function startMockWorker() {
  const auth = new URLSearchParams(location.search).get("auth");
  if (auth === "none" || auth === "unmapped") mockConfig.auth = auth;
  const worker = setupWorker(...handlers);
  await worker.start({ onUnhandledRequest: "bypass", quiet: true });
  // Expose the fake DB for manual poking in devtools / Playwright.
  const mod = await import("./db");
  (window as unknown as { __archmoxMock: unknown }).__archmoxMock = mod;
}
