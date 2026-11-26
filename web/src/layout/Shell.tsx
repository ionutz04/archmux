// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { lazy, Suspense, useState } from "react";
import {
  ActionIcon,
  AppShell,
  Autocomplete,
  Badge,
  Box,
  Burger,
  Button,
  Group,
  Indicator,
  Loader,
  Menu,
  Text,
  Tooltip,
  useComputedColorScheme,
  useMantineColorScheme,
} from "@mantine/core";
import { useDisclosure } from "@mantine/hooks";
import {
  IconBox,
  IconChevronDown,
  IconChevronUp,
  IconDeviceDesktopPlus,
  IconKey,
  IconLogout,
  IconMoon,
  IconSearch,
  IconServer2,
  IconSun,
  IconUser,
} from "@tabler/icons-react";
import { Outlet, useLocation, useNavigate } from "react-router";
import { ErrorBoundary } from "../components/ErrorBoundary";
import { $api } from "../api/client";
import { useAuth } from "../auth/AuthContext";
import { useEventStream } from "../lib/events";
import { resourceLabel, resourcePath } from "../lib/routes";
import { ResourceTree, useResources } from "./ResourceTree";
import { TaskPanel } from "./TaskPanel";
import { CreateDialogs, type CreateKind } from "./CreateDialogs";

const ChangePasswordDialog = lazy(() => import("../pages/access/ChangePasswordDialog"));

export function Shell() {
  const { me, logout } = useAuth();
  const [navOpen, { toggle: toggleNav }] = useDisclosure(true);
  const [tasksOpen, setTasksOpen] = useState(true);
  const [create, setCreate] = useState<CreateKind | null>(null);
  const [pwOpen, setPwOpen] = useState(false);
  const version = $api.useQuery("get", "/version", {}, { staleTime: Infinity });
  const status = $api.useQuery("get", "/cluster/status", {}, { refetchInterval: 30_000 });
  const sse = useEventStream(true);
  const { setColorScheme } = useMantineColorScheme();
  const scheme = useComputedColorScheme("light");
  const nav = useNavigate();
  const loc = useLocation();
  const res = useResources();

  const single = status.data?.mode !== "cluster";
  const clusterLabel = single ? "Datacenter (single node)" : `Datacenter (${status.data?.name ?? "cluster"})`;
  const searchData = (res.data ?? []).map((r) => ({ value: r.id ?? resourceLabel(r), label: `${resourceLabel(r)} · ${r.type}` }));

  return (
    <AppShell
      header={{ height: 48 }}
      navbar={{ width: 280, breakpoint: "sm", collapsed: { mobile: !navOpen, desktop: !navOpen } }}
      footer={{ height: tasksOpen ? 200 : 32 }}
      padding="sm"
    >
      <AppShell.Header>
        <Group h="100%" px="sm" gap="sm" wrap="nowrap">
          <Burger opened={navOpen} onClick={toggleNav} size="sm" aria-label="Toggle resource tree" />
          <Group gap={6} wrap="nowrap" style={{ cursor: "pointer" }} onClick={() => nav("/datacenter/summary")}>
            <IconServer2 size={22} color="var(--mantine-color-orange-6)" />
            <Text fw={700}>archmox</Text>
            <Text size="xs" c="dimmed" visibleFrom="md">
              {version.data?.version ?? ""}
            </Text>
          </Group>
          <Autocomplete
            placeholder="Search"
            leftSection={<IconSearch size={14} />}
            data={searchData}
            limit={20}
            size="xs"
            w={320}
            visibleFrom="sm"
            aria-label="Search resources"
            onOptionSubmit={(id) => {
              const r = res.data?.find((x) => x.id === id);
              if (r) nav(resourcePath(r));
            }}
          />
          <Box style={{ flex: 1 }} />
          <Button size="xs" leftSection={<IconDeviceDesktopPlus size={16} />} onClick={() => setCreate("vm")}>
            Create VM
          </Button>
          <Button size="xs" variant="light" leftSection={<IconBox size={16} />} onClick={() => setCreate("ct")}>
            Create CT
          </Button>
          <Tooltip label={sse === "open" ? "Live updates connected" : `Live updates: ${sse}`}>
            <Indicator color={sse === "open" ? "teal" : "orange"} size={8} processing={sse === "connecting"}>
              <span />
            </Indicator>
          </Tooltip>
          <ActionIcon
            variant="subtle"
            aria-label="Toggle color scheme"
            onClick={() => setColorScheme(scheme === "dark" ? "light" : "dark")}
          >
            {scheme === "dark" ? <IconSun size={18} /> : <IconMoon size={18} />}
          </ActionIcon>
          <Menu position="bottom-end" withinPortal>
            <Menu.Target>
              <Button size="xs" variant="subtle" leftSection={<IconUser size={16} />} rightSection={<IconChevronDown size={14} />}>
                {me.display_name || me.userid}
              </Button>
            </Menu.Target>
            <Menu.Dropdown>
              <Menu.Label>
                {me.userid}
                {me.tokenid ? `!${me.tokenid}` : ""} · {me.method}
              </Menu.Label>
              {me.userid?.endsWith("@local") && (
                <Menu.Item leftSection={<IconKey size={14} />} onClick={() => setPwOpen(true)}>
                  Change password
                </Menu.Item>
              )}
              <Menu.Item leftSection={<IconKey size={14} />} onClick={() => nav("/datacenter/tokens")}>
                API tokens
              </Menu.Item>
              {me.method === "ticket" && (
                <Menu.Item color="red" leftSection={<IconLogout size={14} />} onClick={() => void logout()}>
                  Logout
                </Menu.Item>
              )}
            </Menu.Dropdown>
          </Menu>
        </Group>
      </AppShell.Header>
      <AppShell.Navbar p="xs">
        <ResourceTree clusterLabel={clusterLabel} />
      </AppShell.Navbar>
      <AppShell.Main style={{ display: "flex", flexDirection: "column", height: "100dvh" }}>
        <Suspense
          fallback={
            <Group p="xl">
              <Loader size="sm" />
            </Group>
          }
        >
          <ErrorBoundary resetKey={loc.pathname}>
            <Outlet />
          </ErrorBoundary>
        </Suspense>
      </AppShell.Main>
      <AppShell.Footer>
        <Group justify="space-between" px="xs" h={32} style={{ borderBottom: tasksOpen ? "1px solid var(--mantine-color-default-border)" : undefined }}>
          <Group gap="xs">
            <Text size="sm" fw={600}>
              Tasks
            </Text>
            <RunningCount />
          </Group>
          <ActionIcon variant="subtle" size="sm" onClick={() => setTasksOpen((o) => !o)} aria-label="Toggle task panel">
            {tasksOpen ? <IconChevronDown size={16} /> : <IconChevronUp size={16} />}
          </ActionIcon>
        </Group>
        {tasksOpen && <TaskPanel />}
      </AppShell.Footer>
      <CreateDialogs kind={create} onClose={() => setCreate(null)} />
      {pwOpen && (
        <Suspense fallback={null}>
          <ChangePasswordDialog userid={me.userid ?? ""} onClose={() => setPwOpen(false)} />
        </Suspense>
      )}
    </AppShell>
  );
}

function RunningCount() {
  const tasks = $api.useQuery("get", "/cluster/tasks", {}, { refetchInterval: 10_000 });
  const n = (tasks.data ?? []).filter((t) => t.status === "running").length;
  return n > 0 ? (
    <Badge size="sm" color="blue" variant="light">
      {n} running
    </Badge>
  ) : null;
}
