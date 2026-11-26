// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import "@testing-library/jest-dom/vitest";
import { cleanup, configure } from "@testing-library/react";
import { setupServer } from "msw/node";
import { afterAll, afterEach, beforeAll, beforeEach, vi } from "vitest";
import { handlers } from "../mocks/handlers";
import { mockConfig, resetDB } from "../mocks/db";

export const server = setupServer(...handlers);

// Lazy routes are transformed on first use; give async queries room.
configure({ asyncUtilTimeout: 5000 });

// React Query passes a jsdom AbortSignal, which Node's (undici) Request rejects
// as foreign. Drop it in tests (aborting in-flight requests is not exercised).
{
  const NodeRequest = globalThis.Request;
  class TestRequest extends NodeRequest {
    constructor(input: RequestInfo | URL, init?: RequestInit) {
      if (init?.signal) {
        const { signal: _signal, ...rest } = init;
        init = rest;
      }
      super(input, init);
    }
  }
  globalThis.Request = TestRequest as typeof Request;
}

// jsdom gaps used by Mantine.
Object.defineProperty(window, "matchMedia", {
  writable: true,
  value: vi.fn().mockImplementation((query: string) => ({
    matches: false,
    media: query,
    onchange: null,
    addListener: vi.fn(),
    removeListener: vi.fn(),
    addEventListener: vi.fn(),
    removeEventListener: vi.fn(),
    dispatchEvent: vi.fn(),
  })),
});
// Node >= 25 ships an (empty, unusable) global localStorage that shadows jsdom's.
if (!globalThis.localStorage || typeof globalThis.localStorage.clear !== "function") {
  const mem = new Map<string, string>();
  const storage = {
    getItem: (k: string) => mem.get(k) ?? null,
    setItem: (k: string, v: string) => void mem.set(k, String(v)),
    removeItem: (k: string) => void mem.delete(k),
    clear: () => mem.clear(),
    key: (i: number) => [...mem.keys()][i] ?? null,
    get length() {
      return mem.size;
    },
  };
  Object.defineProperty(globalThis, "localStorage", { value: storage, configurable: true });
  Object.defineProperty(window, "localStorage", { value: storage, configurable: true });
}
class RO {
  observe() {}
  unobserve() {}
  disconnect() {}
}
(globalThis as unknown as { ResizeObserver: unknown }).ResizeObserver = RO;
window.HTMLElement.prototype.scrollIntoView = vi.fn();
window.HTMLElement.prototype.scrollTo = vi.fn() as never;

beforeAll(() => server.listen({ onUnhandledRequest: "error" }));
beforeEach(() => {
  resetDB("rich");
  mockConfig.taskMs = 30;
  mockConfig.auth = "tailscale";
  localStorage.clear();
});
afterEach(() => {
  cleanup();
  server.resetHandlers();
});
afterAll(() => server.close());
