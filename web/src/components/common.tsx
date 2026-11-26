// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { useState, type ReactNode } from "react";
import {
  Alert,
  Button,
  Group,
  Loader,
  Modal,
  Paper,
  Progress,
  Stack,
  Table,
  Text,
  TextInput,
  Title,
  type ButtonProps,
} from "@mantine/core";
import { errorMessage } from "../lib/query";

/** Titled panel used throughout the content area. */
export function Panel({ title, actions, children, p = "sm" }: { title?: ReactNode; actions?: ReactNode; children: ReactNode; p?: string }) {
  return (
    <Paper withBorder p={p} mb="xs">
      {(title || actions) && (
        <Group justify="space-between" mb="xs" gap="xs">
          {title ? <Title order={5}>{title}</Title> : <span />}
          <Group gap={6}>{actions}</Group>
        </Group>
      )}
      {children}
    </Paper>
  );
}

/** Two-column key/value table. */
export function InfoTable({ rows }: { rows: [ReactNode, ReactNode][] }) {
  return (
    <Table verticalSpacing={4} fz="sm">
      <Table.Tbody>
        {rows.map(([k, v], i) => (
          <Table.Tr key={i}>
            <Table.Td fw={500} w="40%" c="dimmed">
              {k}
            </Table.Td>
            <Table.Td style={{ wordBreak: "break-word" }}>{v ?? "-"}</Table.Td>
          </Table.Tr>
        ))}
      </Table.Tbody>
    </Table>
  );
}

export function UsageBar({ label, used, total, text }: { label: string; used?: number; total?: number; text: string }) {
  const pct = total ? Math.min(100, ((used ?? 0) / total) * 100) : 0;
  const color = pct > 90 ? "red" : pct > 75 ? "orange" : "blue";
  return (
    <Stack gap={2}>
      <Group justify="space-between">
        <Text size="sm">{label}</Text>
        <Text size="xs" c="dimmed">
          {text}
        </Text>
      </Group>
      <Progress value={pct} color={color} size="sm" aria-label={label} />
    </Stack>
  );
}

/** Loading / error wrapper for a query result. */
export function QueryState({ q, children }: { q: { isPending: boolean; error: unknown }; children: () => ReactNode }) {
  if (q.isPending) return <Loader size="sm" m="md" />;
  if (q.error)
    return (
      <Alert color="red" m="xs" title="Failed to load">
        {errorMessage(q.error)}
      </Alert>
    );
  return <>{children()}</>;
}

/**
 * Button that asks for confirmation first. With `typeToConfirm`, the user must
 * type that exact text (Proxmox does this for destroy operations).
 */
export function ConfirmButton({
  children,
  title,
  message,
  onConfirm,
  typeToConfirm,
  confirmLabel = "Yes",
  color = "red",
  extra,
  ...btn
}: {
  children: ReactNode;
  title: string;
  message: ReactNode;
  onConfirm: () => void;
  typeToConfirm?: string;
  confirmLabel?: string;
  extra?: ReactNode;
} & ButtonProps) {
  const [open, setOpen] = useState(false);
  const [typed, setTyped] = useState("");
  return (
    <>
      <Button size="xs" variant="default" {...btn} onClick={() => setOpen(true)}>
        {children}
      </Button>
      <Modal opened={open} onClose={() => setOpen(false)} title={title} size="md">
        <Stack>
          <Text size="sm" component="div">
            {message}
          </Text>
          {extra}
          {typeToConfirm && (
            <TextInput
              label={`Type "${typeToConfirm}" to confirm`}
              value={typed}
              onChange={(e) => setTyped(e.currentTarget.value)}
              data-autofocus
            />
          )}
          <Group justify="flex-end">
            <Button variant="default" onClick={() => setOpen(false)}>
              Cancel
            </Button>
            <Button
              color={color}
              disabled={!!typeToConfirm && typed !== typeToConfirm}
              onClick={() => {
                setOpen(false);
                setTyped("");
                onConfirm();
              }}
            >
              {confirmLabel}
            </Button>
          </Group>
        </Stack>
      </Modal>
    </>
  );
}

export function EmptyRow({ cols, text = "No entries" }: { cols: number; text?: string }) {
  return (
    <Table.Tr>
      <Table.Td colSpan={cols}>
        <Text c="dimmed" size="sm">
          {text}
        </Text>
      </Table.Td>
    </Table.Tr>
  );
}

/** Small "managed by config" marker: such objects are reconciled from archmox.yaml. */
export function ManagedBy({ by }: { by?: string }) {
  if (!by) return null;
  return (
    <Text span size="xs" c="dimmed" title="Managed declaratively; local edits may be overwritten">
      ({by})
    </Text>
  );
}
