// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// noVNC console (ARCHITECTURE §5.4): POST .../vncproxy returns a 60 s one-time
// ticket; the browser then opens the vncwebsocket (subprotocol "binary", raw RFB).
import { useEffect, useRef, useState } from "react";
import { Alert, Button, Group, Text } from "@mantine/core";
import { IconMaximize, IconPlugConnected, IconRefresh } from "@tabler/icons-react";
import type RFB from "@novnc/novnc";
import { fetchClient, wsURL } from "../../api/client";
import { errorMessage } from "../../lib/query";

type State = "connecting" | "connected" | "disconnected" | "error";

export default function VNCConsole({ node, vmid }: { node: string; vmid: number }) {
  const host = useRef<HTMLDivElement>(null);
  const rfb = useRef<RFB | null>(null);
  const [state, setState] = useState<State>("connecting");
  const [error, setError] = useState<string | null>(null);
  const [attempt, setAttempt] = useState(0);

  useEffect(() => {
    let cancelled = false;
    setState("connecting");
    setError(null);
    (async () => {
      try {
        const { data } = await fetchClient.POST("/nodes/{node}/qemu/{vmid}/vncproxy", { params: { path: { node, vmid } } });
        const { default: RFBClass } = await import("@novnc/novnc");
        if (cancelled || !host.current || !data?.ticket) return;
        const path = data.ws_path || `/nodes/${encodeURIComponent(node)}/qemu/${vmid}/vncwebsocket`;
        const url = `${wsURL(path)}?vncticket=${encodeURIComponent(data.ticket)}`;
        const r = new RFBClass(host.current, url, { wsProtocols: ["binary"], credentials: { password: data.ticket } });
        r.scaleViewport = true;
        r.background = "#000";
        r.addEventListener("connect", () => setState("connected"));
        r.addEventListener("disconnect", (e: Event) => {
          const clean = (e as CustomEvent<{ clean: boolean }>).detail?.clean;
          setState(clean ? "disconnected" : "error");
          if (!clean) setError("Connection lost or refused");
        });
        r.addEventListener("credentialsrequired", () => r.sendCredentials({ password: data.ticket }));
        rfb.current = r;
      } catch (e) {
        if (!cancelled) {
          setState("error");
          setError(errorMessage(e));
        }
      }
    })();
    return () => {
      cancelled = true;
      rfb.current?.disconnect();
      rfb.current = null;
    };
  }, [node, vmid, attempt]);

  return (
    <div style={{ display: "flex", flexDirection: "column", height: "100%", minHeight: 480 }}>
      <Group justify="space-between" mb={4}>
        <Group gap="xs">
          <IconPlugConnected size={16} color={state === "connected" ? "var(--mantine-color-teal-6)" : "var(--mantine-color-gray-6)"} />
          <Text size="sm">{state}</Text>
        </Group>
        <Group gap={4}>
          <Button size="xs" variant="default" disabled={state !== "connected"} onClick={() => rfb.current?.sendCtrlAltDel()}>
            Ctrl+Alt+Del
          </Button>
          <Button size="xs" variant="default" leftSection={<IconMaximize size={14} />} onClick={() => host.current?.requestFullscreen?.()}>
            Fullscreen
          </Button>
          <Button size="xs" variant="default" leftSection={<IconRefresh size={14} />} onClick={() => setAttempt((a) => a + 1)}>
            Reconnect
          </Button>
        </Group>
      </Group>
      {error && (
        <Alert color="red" mb={4} p="xs">
          {error}
        </Alert>
      )}
      <div ref={host} className="console-host" data-testid="vnc-host" />
    </div>
  );
}
