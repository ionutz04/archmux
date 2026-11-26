// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { useState } from "react";
import { Alert, Button, Code, CopyButton, Group, Modal, Select, Stack, Switch, Table, TextInput } from "@mantine/core";
import { IconAlertTriangle, IconPlus } from "@tabler/icons-react";
import { $api } from "../../api/client";
import type { APIToken, APITokenSecret } from "../../api/types";
import { useAuth } from "../../auth/AuthContext";
import { ConfirmButton, EmptyRow, Panel, QueryState } from "../../components/common";
import { formatDate } from "../../lib/format";
import { useActionCallbacks } from "../../lib/query";

export default function Tokens() {
  const { me } = useAuth();
  const users = $api.useQuery("get", "/access/users");
  const [userid, setUserid] = useState<string>(me.userid ?? "");
  const tokens = $api.useQuery("get", "/access/users/{userid}/tokens", { params: { path: { userid } } }, { enabled: !!userid });
  const [edit, setEdit] = useState<APIToken | "new" | null>(null);
  const [secret, setSecret] = useState<APITokenSecret | null>(null);
  const del = $api.useMutation("delete", "/access/users/{userid}/tokens/{tokenid}", useActionCallbacks({ invalidate: ["/access/users/{userid}/tokens"], success: "Token deleted" }));
  return (
    <Panel
      title="API tokens"
      actions={
        <>
          <Select size="xs" data={(users.data ?? []).map((u) => u.userid)} value={userid} onChange={(x) => setUserid(x ?? "")} searchable aria-label="User" w={260} />
          <Button size="xs" leftSection={<IconPlus size={14} />} onClick={() => setEdit("new")} disabled={!userid}>
            Add
          </Button>
        </>
      }
    >
      <QueryState q={tokens}>
        {() => (
          <Table fz="sm" highlightOnHover>
            <Table.Thead>
              <Table.Tr>
                <Table.Th>Token ID</Table.Th>
                <Table.Th>Privilege separation</Table.Th>
                <Table.Th>Expire</Table.Th>
                <Table.Th>Created</Table.Th>
                <Table.Th>Comment</Table.Th>
                <Table.Th />
              </Table.Tr>
            </Table.Thead>
            <Table.Tbody>
              {(tokens.data ?? []).length === 0 && <EmptyRow cols={6} />}
              {(tokens.data ?? []).map((t) => (
                <Table.Tr key={t.tokenid}>
                  <Table.Td>
                    <Code>
                      {userid}!{t.tokenid}
                    </Code>
                  </Table.Td>
                  <Table.Td>{t.privsep === false ? "no (full user privileges)" : "yes"}</Table.Td>
                  <Table.Td>{t.expire ? formatDate(t.expire) : "never"}</Table.Td>
                  <Table.Td>{formatDate(t.created_at)}</Table.Td>
                  <Table.Td>{t.comment}</Table.Td>
                  <Table.Td>
                    <Group gap={4} justify="flex-end" wrap="nowrap">
                      <Button size="xs" variant="default" onClick={() => setEdit(t)}>
                        Edit
                      </Button>
                      <ConfirmButton
                        title="Delete token"
                        message={`Delete ${userid}!${t.tokenid}? Clients using it stop working immediately.`}
                        onConfirm={() => del.mutate({ params: { path: { userid, tokenid: t.tokenid ?? "" } } })}
                      >
                        Delete
                      </ConfirmButton>
                    </Group>
                  </Table.Td>
                </Table.Tr>
              ))}
            </Table.Tbody>
          </Table>
        )}
      </QueryState>
      {edit && <TokenDialog userid={userid} token={edit === "new" ? undefined : edit} onClose={() => setEdit(null)} onSecret={setSecret} />}
      {secret && <SecretDialog secret={secret} onClose={() => setSecret(null)} />}
    </Panel>
  );
}

function TokenDialog({ userid, token, onClose, onSecret }: { userid: string; token?: APIToken; onClose: () => void; onSecret: (s: APITokenSecret) => void }) {
  // Re-read the token so edits start from the stored values.
  const fresh = $api.useQuery("get", "/access/users/{userid}/tokens/{tokenid}", { params: { path: { userid, tokenid: token?.tokenid ?? "" } } }, { enabled: !!token });
  const base = fresh.data ?? token;
  const [v, setV] = useState<APIToken>(base ?? { tokenid: "", privsep: true });
  const inv = { invalidate: ["/access/users/{userid}/tokens"] };
  const create = $api.useMutation(
    "post",
    "/access/users/{userid}/tokens/{tokenid}",
    useActionCallbacks({
      ...inv,
      onDone: (d) => {
        onSecret(d as APITokenSecret);
        onClose();
      },
    }),
  );
  const update = $api.useMutation("put", "/access/users/{userid}/tokens/{tokenid}", useActionCallbacks({ ...inv, success: "Token saved", onDone: onClose }));
  const body = { comment: v.comment, expire: v.expire, privsep: v.privsep };
  return (
    <Modal opened onClose={onClose} title={token ? `Edit token ${token.tokenid}` : `Add token for ${userid}`}>
      <form
        onSubmit={(e) => {
          e.preventDefault();
          const path = { userid, tokenid: v.tokenid ?? "" };
          if (token) update.mutate({ params: { path }, body });
          else create.mutate({ params: { path }, body });
        }}
      >
        <Stack>
          <TextInput label="Token ID" required disabled={!!token} value={v.tokenid ?? ""} onChange={(e) => setV({ ...v, tokenid: e.currentTarget.value })} />
          <TextInput
            label="Expire"
            type="date"
            value={v.expire ? v.expire.slice(0, 10) : ""}
            onChange={(e) => setV({ ...v, expire: e.currentTarget.value ? new Date(e.currentTarget.value).toISOString() : undefined })}
          />
          <Switch
            label="Privilege separation (token ACLs ∩ user ACLs)"
            checked={v.privsep !== false}
            onChange={(e) => setV({ ...v, privsep: e.currentTarget.checked })}
          />
          <TextInput label="Comment" value={v.comment ?? ""} onChange={(e) => setV({ ...v, comment: e.currentTarget.value })} />
          <Group justify="flex-end">
            <Button variant="default" onClick={onClose}>
              Cancel
            </Button>
            <Button type="submit" loading={create.isPending || update.isPending}>
              {token ? "Save" : "Add"}
            </Button>
          </Group>
        </Stack>
      </form>
    </Modal>
  );
}

/** The secret is returned exactly once (ARCHITECTURE §8.2). */
export function SecretDialog({ secret, onClose }: { secret: APITokenSecret; onClose: () => void }) {
  const header = `ArchmoxAPIToken=${secret.full_tokenid}=${secret.value}`;
  return (
    <Modal opened onClose={onClose} title="Token secret" size="lg" closeOnClickOutside={false}>
      <Stack>
        <Alert color="orange" icon={<IconAlertTriangle />}>
          Copy the secret now. It is shown only once and cannot be retrieved later.
        </Alert>
        <TextInput label="Token ID" readOnly value={secret.full_tokenid ?? ""} />
        <TextInput label="Secret" readOnly value={secret.value ?? ""} data-testid="token-secret" />
        <TextInput label="Authorization header" readOnly value={header} />
        <Group justify="flex-end">
          <CopyButton value={secret.value ?? ""}>
            {({ copied, copy }) => (
              <Button variant="default" onClick={copy}>
                {copied ? "Copied" : "Copy secret"}
              </Button>
            )}
          </CopyButton>
          <Button onClick={onClose}>Done</Button>
        </Group>
      </Stack>
    </Modal>
  );
}
