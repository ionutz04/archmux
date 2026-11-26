// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import type { ReactNode } from "react";
import { Box, Group, NavLink, Paper, ScrollArea, Stack, Text, Title } from "@mantine/core";
import { Navigate, useNavigate, useParams } from "react-router";

export interface TabDef {
  value: string;
  label: string;
  icon?: ReactNode;
  render: () => ReactNode;
  hidden?: boolean;
  /** Group heading shown above this tab (Proxmox-style section separators). */
  section?: string;
}

/**
 * Proxmox-like object page: title bar with actions, a vertical list of
 * sub-views on the left and the selected view on the right. The selected tab
 * is the `:tab` route parameter.
 */
export function ObjectView({
  title,
  icon,
  badges,
  actions,
  tabs,
  base,
  loading,
}: {
  title: ReactNode;
  icon?: ReactNode;
  badges?: ReactNode;
  actions?: ReactNode;
  tabs: TabDef[];
  base: string;
  /** Tabs still depend on data being loaded: don't redirect an unknown :tab yet. */
  loading?: boolean;
}) {
  const { tab } = useParams();
  const nav = useNavigate();
  const visible = tabs.filter((t) => !t.hidden);
  const current = visible.find((t) => t.value === tab);
  if (!current && loading) return null;
  if (!current) return <Navigate to={`${base}/${visible[0]?.value ?? "summary"}`} replace />;
  return (
    <Stack gap="xs" style={{ flex: 1, minHeight: 0 }}>
      <Paper withBorder px="sm" py={6}>
        <Group justify="space-between" wrap="nowrap">
          <Group gap="xs" wrap="nowrap">
            {icon}
            <Title order={4} style={{ whiteSpace: "nowrap" }}>
              {title}
            </Title>
            {badges}
          </Group>
          <Group gap={6} wrap="wrap" justify="flex-end">
            {actions}
          </Group>
        </Group>
      </Paper>
      <Group align="stretch" gap="xs" wrap="nowrap" style={{ flex: 1, minHeight: 0 }}>
        <Paper withBorder w={190} style={{ flexShrink: 0 }}>
          <ScrollArea h="100%">
            <nav aria-label="Views">
              {visible.map((t) => (
                <Box key={t.value}>
                  {t.section && (
                    <Text size="xs" c="dimmed" fw={600} px="sm" pt="xs" tt="uppercase">
                      {t.section}
                    </Text>
                  )}
                  <NavLink
                    label={t.label}
                    leftSection={t.icon}
                    active={t.value === current.value}
                    onClick={() => nav(`${base}/${t.value}`)}
                    py={5}
                    styles={{ label: { fontSize: 13 } }}
                  />
                </Box>
              ))}
            </nav>
          </ScrollArea>
        </Paper>
        <Box style={{ flex: 1, minWidth: 0, overflow: "auto" }} data-testid={`view-${current.value}`}>
          {current.render()}
        </Box>
      </Group>
    </Stack>
  );
}
