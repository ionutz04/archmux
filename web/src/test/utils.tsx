// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { render } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { ReactNode } from "react";
import { MemoryRouter } from "react-router";
import { App, Providers } from "../App";
import { makeQueryClient } from "../lib/query";
import { server } from "./setup";

export interface Recorded {
  method: string;
  path: string;
  search: string;
  headers: Headers;
  body: unknown;
}

/** Records every request MSW sees (body parsed as JSON when possible). */
export function recordRequests() {
  const list: Recorded[] = [];
  const pending: Promise<void>[] = [];
  const listener = ({ request }: { request: Request }) => {
    const url = new URL(request.url);
    const clone = request.clone();
    pending.push(
      clone
        .text()
        .then((t) => {
          let body: unknown = t;
          try {
            body = t ? JSON.parse(t) : undefined;
          } catch {
            /* not JSON */
          }
          list.push({ method: request.method, path: decodeURIComponent(url.pathname), search: url.search, headers: request.headers, body });
        })
        .catch(() => undefined),
    );
  };
  server.events.on("request:start", listener);
  return {
    list,
    async settle() {
      await Promise.all(pending);
    },
    find(method: string, path: string | RegExp) {
      return list.filter((r) => r.method === method && (typeof path === "string" ? r.path === path : path.test(r.path)));
    },
    stop() {
      server.events.removeListener("request:start", listener);
    },
  };
}

export function renderApp(path: string) {
  const user = userEvent.setup();
  const client = makeQueryClient();
  const utils = render(<App client={client} initialPath={path} />);
  return { user, client, ...utils };
}

/** Render a component inside all providers (auth via the mock's Tailscale identity) and a router. */
export function renderWithProviders(ui: ReactNode, path = "/") {
  const user = userEvent.setup();
  const client = makeQueryClient();
  const utils = render(
    <Providers client={client}>
      <MemoryRouter initialEntries={[path]}>{ui}</MemoryRouter>
    </Providers>,
  );
  return { user, client, ...utils };
}
