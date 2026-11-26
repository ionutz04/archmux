// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Authentication gate (ARCHITECTURE §8):
// - Tailscale identity: GET /access/me succeeds without a login screen.
// - Otherwise (401) the PAM/local login form is shown; POST /access/ticket sets
//   the HttpOnly cookie and returns the CSRF token we send on unsafe requests.
import { createContext, useCallback, useContext, useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { Alert, Button, Center, Code, Loader, Paper, Stack, Text, Title } from "@mantine/core";
import { useQueryClient } from "@tanstack/react-query";
import { $api, ApiError, fetchClient, getCSRFToken, onUnauthorized, setCSRFToken } from "../api/client";
import type { Me, Ticket } from "../api/types";
import { LoginPage } from "./LoginPage";

interface AuthApi {
  me: Me;
  logout: () => Promise<void>;
  /** True if the caller holds `priv` on `path` (or any parent path, Proxmox-style propagation approximated). */
  can: (path: string, priv: string) => boolean;
  /** Remember a fresh ticket so it can be renewed before it expires. */
  rememberTicket: (t: Ticket) => void;
}

const Ctx = createContext<AuthApi | null>(null);

export function useAuth(): AuthApi {
  const v = useContext(Ctx);
  if (!v) throw new Error("useAuth outside AuthGate");
  return v;
}

/** Ticket kept in memory only (the cookie is HttpOnly), used for renewal. */
const ticketRef: { current: Ticket | null } = { current: null };
const RENEW_MS = 30 * 60 * 1000;

export function hasPriv(me: Me, path: string, priv: string): boolean {
  if (me.userid === "root@pam") return true;
  const perms = me.permissions ?? {};
  // Walk from the most specific path up to "/".
  let p = path || "/";
  for (;;) {
    const privs = perms[p];
    if (privs) return privs.includes(priv);
    if (p === "/") return false;
    const i = p.lastIndexOf("/");
    p = i <= 0 ? "/" : p.slice(0, i);
  }
}

export function AuthGate({ children }: { children: ReactNode }) {
  const qc = useQueryClient();
  const me = $api.useQuery("get", "/access/me", {}, { retry: false, staleTime: 60_000 });
  const refetchMe = me.refetch;
  const [forceLogin, setForceLogin] = useState(false);

  useEffect(
    () =>
      onUnauthorized(() => {
        ticketRef.current = null;
        void refetchMe();
      }),
    [refetchMe],
  );

  const renewTimer = useRef<ReturnType<typeof setInterval> | undefined>(undefined);
  const rememberTicket = useCallback((t: Ticket) => {
    ticketRef.current = t;
    if (t.csrf_token) setCSRFToken(t.csrf_token);
    if (renewTimer.current) clearInterval(renewTimer.current);
    renewTimer.current = setInterval(async () => {
      const cur = ticketRef.current;
      if (!cur?.ticket || !cur.username) return;
      try {
        const { data } = await fetchClient.POST("/access/ticket", { body: { username: cur.username, password: cur.ticket } });
        if (data) rememberTicket(data);
      } catch {
        /* the next 401 shows the login form */
      }
    }, RENEW_MS);
  }, []);
  useEffect(() => () => renewTimer.current && clearInterval(renewTimer.current), []);

  const logout = useCallback(async () => {
    try {
      await fetchClient.DELETE("/access/ticket");
    } catch {
      /* ignore */
    }
    ticketRef.current = null;
    setCSRFToken(undefined);
    qc.clear();
    await refetchMe();
  }, [qc, refetchMe]);

  const api = useMemo<AuthApi | null>(
    () =>
      me.data
        ? { me: me.data, logout, rememberTicket, can: (path: string, priv: string) => hasPriv(me.data!, path, priv) }
        : null,
    [me.data, logout, rememberTicket],
  );

  if (me.isPending) {
    return (
      <Center h="100vh">
        <Loader />
      </Center>
    );
  }
  const err = me.error as unknown;
  if (err instanceof ApiError && err.status === 403 && !forceLogin) return <NotMapped err={err} onLogin={() => setForceLogin(true)} />;
  if (err && !(err instanceof ApiError && (err.status === 401 || err.status === 403))) {
    return (
      <Center h="100vh">
        <Alert color="red" title="Cannot reach archmoxd">
          <Text size="sm">{err instanceof Error ? err.message : String(err)}</Text>
          <Button mt="sm" size="xs" onClick={() => refetchMe()}>
            Retry
          </Button>
        </Alert>
      </Center>
    );
  }
  // Ticket session without a CSRF token (e.g. storage cleared): unsafe calls would
  // fail, so ask for a fresh login.
  const needsLogin = !api || (api.me.method === "ticket" && !getCSRFToken());
  if (needsLogin) {
    return (
      <LoginPage
        reason={api ? "Your session must be renewed." : undefined}
        onLoggedIn={(t) => {
          rememberTicket(t);
          setForceLogin(false);
          void refetchMe();
        }}
      />
    );
  }
  return <Ctx.Provider value={api}>{children}</Ctx.Provider>;
}

function NotMapped({ err, onLogin }: { err: ApiError; onLogin: () => void }) {
  return (
    <Center h="100vh">
      <Paper withBorder p="xl" maw={560}>
        <Stack>
          <Title order={3}>Your tailnet identity has no archmox account</Title>
          <Text size="sm">{err.message}</Text>
          <Text size="sm">
            Ask an administrator to map your login in <Code>/etc/archmox/archmox.yaml</Code> under{" "}
            <Code>auth.tailscale.users</Code> (or create the user <Code>&lt;login&gt;@tailscale</Code> in Datacenter → Permissions →
            Users), then reload.
          </Text>
          <Button variant="light" onClick={onLogin}>
            Sign in with a PAM or local account instead
          </Button>
        </Stack>
      </Paper>
    </Center>
  );
}
