// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { useState } from "react";
import { Alert, Badge, Button, Checkbox, Group, Stack, Table, Text, Textarea, TextInput } from "@mantine/core";
import { parse } from "yaml";
import { $api } from "../../api/client";
import type { ApplyRequest, ApplyResult } from "../../api/types";
import { EmptyRow, Panel } from "../../components/common";
import { useActionCallbacks } from "../../lib/query";

const EXAMPLE = `# Same schema as the resources: section of /etc/archmox/archmox.yaml
storages:
  - storage: iso-nfs
    type: nfs
    server: 192.168.88.5
    export: /srv/nfs/iso
    content: [iso, vztmpl]
users:
  - userid: alice@tailscale
    comment: added from the UI
acl:
  - path: /vms
    type: user
    ugid: alice@tailscale
    roleid: VMUser
`;

const ACTION_COLOR: Record<string, string> = { create: "teal", update: "blue", delete: "red", noop: "gray" };

/** POST /apply: plan (dry run) then apply a declarative resource document. */
export default function ApplyPage() {
  const [text, setText] = useState(EXAMPLE);
  const [prune, setPrune] = useState(false);
  const [owner, setOwner] = useState("ui");
  const [parseError, setParseError] = useState<string | null>(null);
  const [result, setResult] = useState<{ dry: boolean; r: ApplyResult } | null>(null);
  const cb = useActionCallbacks({ invalidate: ["/storage", "/access", "/nodes", "/cluster"] });
  const apply = $api.useMutation("post", "/apply", { onError: cb.onError });

  const run = (dry: boolean) => {
    let doc: ApplyRequest;
    try {
      const parsed = parse(text) ?? {};
      if (typeof parsed !== "object" || Array.isArray(parsed)) throw new Error("top level must be a mapping");
      doc = parsed as ApplyRequest;
      setParseError(null);
    } catch (e) {
      setParseError(String(e));
      return;
    }
    apply.mutate(
      { body: { ...doc, dry_run: dry, prune, owner: owner || undefined } },
      {
        onSuccess: (r) => {
          setResult({ dry, r: r ?? {} });
          if (!dry) cb.onSuccess(r);
        },
      },
    );
  };

  return (
    <Stack gap="xs">
      <Panel title="Declarative apply" actions={<Text size="xs" c="dimmed">POST /api/v1/apply · same engine as Ansible and archmox.yaml</Text>}>
        <Textarea
          value={text}
          onChange={(e) => setText(e.currentTarget.value)}
          autosize
          minRows={12}
          maxRows={30}
          styles={{ input: { fontFamily: "var(--mantine-font-family-monospace)", fontSize: 12 } }}
          aria-label="Resources (YAML or JSON)"
        />
        <Group mt="xs" justify="space-between">
          <Group>
            <TextInput size="xs" label="Owner" value={owner} onChange={(e) => setOwner(e.currentTarget.value)} w={140} />
            <Checkbox mt="lg" label="Prune (delete objects of this owner that are not listed)" checked={prune} onChange={(e) => setPrune(e.currentTarget.checked)} />
          </Group>
          <Group mt="lg">
            <Button variant="default" onClick={() => run(true)} loading={apply.isPending && apply.variables?.body?.dry_run === true}>
              Plan (dry run)
            </Button>
            <Button onClick={() => run(false)} loading={apply.isPending && apply.variables?.body?.dry_run === false}>
              Apply
            </Button>
          </Group>
        </Group>
        {parseError && (
          <Alert color="red" mt="xs" title="Invalid YAML">
            {parseError}
          </Alert>
        )}
      </Panel>
      {result && (
        <Panel title={result.dry ? "Plan" : "Result"} actions={<Badge color={result.r.changed ? "orange" : "gray"}>{result.r.changed ? "changes" : "no changes"}</Badge>}>
          <Table fz="sm">
            <Table.Thead>
              <Table.Tr>
                <Table.Th>Action</Table.Th>
                <Table.Th>Kind</Table.Th>
                <Table.Th>ID</Table.Th>
                <Table.Th>Fields</Table.Th>
              </Table.Tr>
            </Table.Thead>
            <Table.Tbody>
              {(result.r.changes ?? []).length === 0 && <EmptyRow cols={4} text="Nothing to do." />}
              {(result.r.changes ?? []).map((c, i) => (
                <Table.Tr key={i}>
                  <Table.Td>
                    <Badge color={ACTION_COLOR[c.action ?? ""] ?? "gray"} variant="light">
                      {c.action}
                    </Badge>
                    {c.pending && (
                      <Badge ml={4} color="orange" variant="outline" size="xs">
                        pending
                      </Badge>
                    )}
                  </Table.Td>
                  <Table.Td>{c.kind}</Table.Td>
                  <Table.Td>{c.id}</Table.Td>
                  <Table.Td>
                    <Text size="xs" ff="monospace">
                      {Object.entries(c.fields ?? {})
                        .map(([k, v]) => `${k}=${v}`)
                        .join("  ")}
                    </Text>
                  </Table.Td>
                </Table.Tr>
              ))}
            </Table.Tbody>
          </Table>
        </Panel>
      )}
    </Stack>
  );
}
