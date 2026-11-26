// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { lazy, useState } from "react";
import { MantineProvider, createTheme } from "@mantine/core";
import { Notifications } from "@mantine/notifications";
import { QueryClientProvider, type QueryClient } from "@tanstack/react-query";
import { createBrowserRouter, createMemoryRouter, Navigate, RouterProvider, type RouteObject } from "react-router";
import { AuthGate } from "./auth/AuthContext";
import { TaskProvider } from "./components/tasks/TaskContext";
import { Shell } from "./layout/Shell";
import { makeQueryClient } from "./lib/query";

const DatacenterView = lazy(() => import("./pages/datacenter/DatacenterView"));
const NodeView = lazy(() => import("./pages/node/NodeView"));
const VMView = lazy(() => import("./pages/vm/VMView"));
const CTView = lazy(() => import("./pages/ct/CTView"));
const StorageView = lazy(() => import("./pages/storage/StorageView"));
const LibvirtNetworkView = lazy(() => import("./pages/network/LibvirtNetworkView"));

export const theme = createTheme({
  primaryColor: "orange",
  defaultRadius: "sm",
  fontFamily: "Inter, system-ui, -apple-system, Segoe UI, Roboto, sans-serif",
  fontFamilyMonospace: "JetBrains Mono, ui-monospace, SFMono-Regular, Menlo, monospace",
});

export const routes: RouteObject[] = [
  {
    path: "/",
    element: <Shell />,
    children: [
      { index: true, element: <Navigate to="/datacenter/summary" replace /> },
      { path: "datacenter/:tab?", element: <DatacenterView /> },
      { path: "node/:node/:tab?", element: <NodeView /> },
      { path: "node/:node/qemu/:vmid/:tab?", element: <VMView /> },
      { path: "node/:node/lxc/:vmid/:tab?", element: <CTView /> },
      { path: "node/:node/storage/:storage/:tab?", element: <StorageView /> },
      { path: "node/:node/network/:iface/:tab?", element: <LibvirtNetworkView /> },
      { path: "*", element: <Navigate to="/datacenter/summary" replace /> },
    ],
  },
];

export function Providers({ client, children }: { client: QueryClient; children: React.ReactNode }) {
  return (
    <MantineProvider theme={theme} defaultColorScheme="auto">
      <Notifications position="top-right" limit={5} />
      <QueryClientProvider client={client}>
        <TaskProvider>
          <AuthGate>{children}</AuthGate>
        </TaskProvider>
      </QueryClientProvider>
    </MantineProvider>
  );
}

/** The application. `initialPath` (tests) uses an in-memory router. */
export function App({ client, initialPath }: { client?: QueryClient; initialPath?: string }) {
  const [qc] = useState(() => client ?? makeQueryClient());
  const [router] = useState(() => (initialPath ? createMemoryRouter(routes, { initialEntries: [initialPath] }) : browserRouter()));
  return (
    <Providers client={qc}>
      <RouterProvider router={router} />
    </Providers>
  );
}

let _browserRouter: ReturnType<typeof createBrowserRouter> | undefined;
function browserRouter() {
  _browserRouter ??= createBrowserRouter(routes);
  return _browserRouter;
}
