// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { useState } from "react";
import { Alert, Button, Center, Paper, PasswordInput, Select, Stack, Text, TextInput, Title } from "@mantine/core";
import { IconServer2 } from "@tabler/icons-react";
import { $api } from "../api/client";
import type { Ticket } from "../api/types";
import { errorMessage } from "../lib/query";

/** PAM / local-realm login (shown only when there is no Tailscale identity). */
export function LoginPage({ onLoggedIn, reason }: { onLoggedIn: (t: Ticket) => void; reason?: string }) {
  const realms = $api.useQuery("get", "/access/realms", {}, { retry: false });
  const options = (realms.data ?? [{ realm: "pam" as const }, { realm: "local" as const }])
    .filter((r) => r.realm !== "tailscale")
    .map((r) => ({ value: r.realm ?? "pam", label: r.comment ? `${r.comment} (${r.realm})` : realmLabel(r.realm) }));
  const defaultRealm = realms.data?.find((r) => r.default && r.realm !== "tailscale")?.realm ?? "pam";
  const [user, setUser] = useState("");
  const [password, setPassword] = useState("");
  const [realm, setRealm] = useState<string | null>(null);
  const login = $api.useMutation("post", "/access/ticket", {
    onSuccess: (t) => t && onLoggedIn(t),
  });
  const effRealm = realm ?? defaultRealm;
  const username = user.includes("@") ? user : `${user}@${effRealm}`;
  return (
    <Center h="100vh" bg="var(--mantine-color-body)">
      <Paper withBorder shadow="md" p="xl" w={380} radius="md">
        <form
          onSubmit={(e) => {
            e.preventDefault();
            login.mutate({ body: { username, password } });
          }}
        >
          <Stack>
            <Title order={3} style={{ display: "flex", alignItems: "center", gap: 8 }}>
              <IconServer2 /> archmox login
            </Title>
            <Text size="xs" c="dimmed">
              Tailscale users are signed in automatically. Use a PAM or local account otherwise.
            </Text>
            {reason && <Alert color="yellow">{reason}</Alert>}
            <TextInput label="User name" value={user} onChange={(e) => setUser(e.currentTarget.value)} required autoFocus autoComplete="username" />
            <PasswordInput
              label="Password"
              value={password}
              onChange={(e) => setPassword(e.currentTarget.value)}
              required
              autoComplete="current-password"
            />
            <Select label="Realm" data={options} value={effRealm} onChange={setRealm} allowDeselect={false} disabled={user.includes("@")} />
            {login.error && (
              <Alert color="red" title="Login failed">
                {errorMessage(login.error)}
              </Alert>
            )}
            <Button type="submit" loading={login.isPending} disabled={!user || !password}>
              Login
            </Button>
          </Stack>
        </form>
      </Paper>
    </Center>
  );
}

function realmLabel(r?: string) {
  switch (r) {
    case "pam":
      return "Linux PAM (pam)";
    case "local":
      return "archmox local (local)";
    default:
      return r ?? "";
  }
}
