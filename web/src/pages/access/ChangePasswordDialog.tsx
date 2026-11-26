// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { useState } from "react";
import { Button, Group, Modal, PasswordInput, Stack } from "@mantine/core";
import { $api } from "../../api/client";
import { useActionCallbacks } from "../../lib/query";

/** PUT /access/password (local realm). */
export default function ChangePasswordDialog({ userid, onClose }: { userid: string; onClose: () => void }) {
  const [pw, setPw] = useState("");
  const [pw2, setPw2] = useState("");
  const change = $api.useMutation("put", "/access/password", useActionCallbacks({ success: "Password changed", onDone: onClose }));
  const mismatch = pw2 !== "" && pw !== pw2;
  return (
    <Modal opened onClose={onClose} title={`Change password: ${userid}`}>
      <form
        onSubmit={(e) => {
          e.preventDefault();
          change.mutate({ body: { userid, password: pw } });
        }}
      >
        <Stack>
          <PasswordInput label="New password" required minLength={8} value={pw} onChange={(e) => setPw(e.currentTarget.value)} />
          <PasswordInput label="Confirm" required value={pw2} error={mismatch ? "Passwords differ" : undefined} onChange={(e) => setPw2(e.currentTarget.value)} />
          <Group justify="flex-end">
            <Button variant="default" onClick={onClose}>
              Cancel
            </Button>
            <Button type="submit" disabled={!pw || pw !== pw2} loading={change.isPending}>
              Change
            </Button>
          </Group>
        </Stack>
      </form>
    </Modal>
  );
}
