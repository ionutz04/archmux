// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// xterm.js terminal for the VM serial console, the CT console and the node shell.
//
// WebSocket protocol (documented in docs/WORKPLAN.md §5, "termproxy WS"):
//   URL     .../termproxy/ws?vncticket=<one-time ticket from POST .../termproxy>
//   server → client  binary (or text) frames: terminal output bytes
//   client → server  binary frames: terminal input bytes (UTF-8)
//                    text frames: JSON control {"type":"resize","cols":N,"rows":M} | {"type":"ping"}
import { useEffect, useRef, useState } from "react";
import { Alert, Button, Group, Text } from "@mantine/core";
import { IconPlugConnected, IconRefresh } from "@tabler/icons-react";
import "@xterm/xterm/css/xterm.css";
import { fetchClient, wsURL } from "../../api/client";
import { errorMessage } from "../../lib/query";

export type TermTarget = { kind: "host"; node: string } | { kind: "qemu"; node: string; vmid: number; serial?: string } | { kind: "lxc"; node: string; vmid: number; mode?: "console" | "shell" };

async function getTicket(t: TermTarget) {
  if (t.kind === "host") return (await fetchClient.POST("/nodes/{node}/termproxy", { params: { path: { node: t.node } } })).data;
  if (t.kind === "qemu")
    return (await fetchClient.POST("/nodes/{node}/qemu/{vmid}/termproxy", { params: { path: { node: t.node, vmid: t.vmid } }, body: { serial: t.serial ?? "serial0" } })).data;
  return (await fetchClient.POST("/nodes/{node}/lxc/{vmid}/termproxy", { params: { path: { node: t.node, vmid: t.vmid } }, body: { mode: t.mode ?? "console" } })).data;
}

function defaultWSPath(t: TermTarget) {
  const n = encodeURIComponent(t.node);
  if (t.kind === "host") return `/nodes/${n}/termproxy/ws`;
  return `/nodes/${n}/${t.kind}/${t.vmid}/termproxy/ws`;
}

export function resizeMessage(cols: number, rows: number) {
  return JSON.stringify({ type: "resize", cols, rows });
}

type State = "connecting" | "connected" | "closed" | "error";

export default function XtermConsole({ target }: { target: TermTarget }) {
  const host = useRef<HTMLDivElement>(null);
  const [state, setState] = useState<State>("connecting");
  const [error, setError] = useState<string | null>(null);
  const [attempt, setAttempt] = useState(0);
  const key = JSON.stringify(target);

  useEffect(() => {
    const t = JSON.parse(key) as TermTarget;
    let disposed = false;
    let ws: WebSocket | undefined;
    let ping: ReturnType<typeof setInterval> | undefined;
    const cleanups: (() => void)[] = [];
    setState("connecting");
    setError(null);
    (async () => {
      try {
        const [{ Terminal }, { FitAddon }, ticket] = await Promise.all([import("@xterm/xterm"), import("@xterm/addon-fit"), getTicket(t)]);
        if (disposed || !host.current || !ticket?.ticket) return;
        const term = new Terminal({ cursorBlink: true, fontSize: 13, fontFamily: "JetBrains Mono, ui-monospace, monospace", scrollback: 5000, theme: { background: "#000000" } });
        const fit = new FitAddon();
        term.loadAddon(fit);
        term.open(host.current);
        fit.fit();
        cleanups.push(() => term.dispose());
        const path = ticket.ws_path || defaultWSPath(t);
        const url = `${wsURL(path)}${path.includes("?") ? "&" : "?"}vncticket=${encodeURIComponent(ticket.ticket)}`;
        ws = new WebSocket(url);
        ws.binaryType = "arraybuffer";
        const enc = new TextEncoder();
        const sendResize = () => ws?.readyState === WebSocket.OPEN && ws.send(resizeMessage(term.cols, term.rows));
        ws.onopen = () => {
          setState("connected");
          sendResize();
          term.focus();
          ping = setInterval(() => ws?.readyState === WebSocket.OPEN && ws.send(JSON.stringify({ type: "ping" })), 30_000);
        };
        ws.onmessage = (ev) => term.write(typeof ev.data === "string" ? ev.data : new Uint8Array(ev.data as ArrayBuffer));
        ws.onclose = (ev) => {
          setState(ev.wasClean ? "closed" : "error");
          if (!ev.wasClean) setError(`Connection closed (${ev.code}${ev.reason ? `: ${ev.reason}` : ""})`);
          term.write("\r\n\x1b[33m[connection closed]\x1b[0m\r\n");
        };
        const d1 = term.onData((data) => ws?.readyState === WebSocket.OPEN && ws.send(enc.encode(data)));
        const d2 = term.onBinary((data) => ws?.readyState === WebSocket.OPEN && ws.send(Uint8Array.from(data, (c) => c.charCodeAt(0))));
        const d3 = term.onResize(sendResize);
        cleanups.push(() => {
          d1.dispose();
          d2.dispose();
          d3.dispose();
        });
        const ro = new ResizeObserver(() => fit.fit());
        ro.observe(host.current);
        cleanups.push(() => ro.disconnect());
      } catch (e) {
        if (!disposed) {
          setState("error");
          setError(errorMessage(e));
        }
      }
    })();
    return () => {
      disposed = true;
      if (ping) clearInterval(ping);
      ws?.close();
      cleanups.forEach((c) => c());
    };
  }, [key, attempt]);

  return (
    <div style={{ display: "flex", flexDirection: "column", height: "100%", minHeight: 420 }}>
      <Group justify="space-between" mb={4}>
        <Group gap="xs">
          <IconPlugConnected size={16} color={state === "connected" ? "var(--mantine-color-teal-6)" : "var(--mantine-color-gray-6)"} />
          <Text size="sm">{state}</Text>
        </Group>
        <Button size="xs" variant="default" leftSection={<IconRefresh size={14} />} onClick={() => setAttempt((a) => a + 1)}>
          Reconnect
        </Button>
      </Group>
      {error && (
        <Alert color="red" mb={4} p="xs">
          {error}
        </Alert>
      )}
      <div ref={host} className="console-host" style={{ padding: 4 }} data-testid="xterm-host" />
    </div>
  );
}
