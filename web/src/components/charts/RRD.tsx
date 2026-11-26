// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { useState } from "react";
import { Group, SegmentedControl, SimpleGrid, Text } from "@mantine/core";
import { $api } from "../../api/client";
import type { RRDPoint, Timeframe } from "../../api/types";
import { formatBytes } from "../../lib/format";
import { TimeChart, type Series } from "./TimeChart";

const C = {
  blue: "var(--mantine-color-blue-6)",
  orange: "var(--mantine-color-orange-6)",
  teal: "var(--mantine-color-teal-6)",
  grape: "var(--mantine-color-grape-6)",
  red: "var(--mantine-color-red-6)",
};

interface ChartDef {
  title: string;
  series: Series[];
  format: (v: number) => string;
  max?: number;
}

const pct = (v: number) => `${(v * 100).toFixed(0)}%`;
const bytes = (v: number) => formatBytes(v, 1);
const rate = (v: number) => `${formatBytes(v, 1)}/s`;

const CHARTS: ChartDef[] = [
  { title: "CPU usage", series: [{ key: "cpu", label: "CPU", color: C.blue }, { key: "iowait", label: "IO delay", color: C.orange }], format: pct },
  { title: "Server load", series: [{ key: "loadavg", label: "Load average", color: C.grape }], format: (v) => v.toFixed(2) },
  {
    title: "Memory usage",
    series: [
      { key: "maxmem", label: "Total", color: C.teal },
      { key: "mem", label: "Used", color: C.blue },
      { key: "memtotal", label: "Total", color: C.teal },
      { key: "memused", label: "Used", color: C.blue },
    ],
    format: bytes,
  },
  { title: "Network traffic", series: [{ key: "netin", label: "In", color: C.blue }, { key: "netout", label: "Out", color: C.orange }], format: rate },
  { title: "Disk IO", series: [{ key: "diskread", label: "Read", color: C.blue }, { key: "diskwrite", label: "Write", color: C.orange }], format: rate },
  { title: "Usage", series: [{ key: "total", label: "Total", color: C.teal }, { key: "used", label: "Used", color: C.blue }], format: bytes },
];

/** Renders every chart whose series exist in the samples. */
export function RRDGraphs({ data }: { data: RRDPoint[] | undefined }) {
  const keys = new Set<string>();
  for (const p of data ?? []) for (const k of Object.keys(p)) keys.add(k);
  const charts = CHARTS.map((c) => ({ ...c, series: c.series.filter((s) => keys.has(s.key)) })).filter((c) => c.series.length > 0);
  if (charts.length === 0) return <Text size="sm" c="dimmed">No statistics yet.</Text>;
  return (
    <SimpleGrid cols={{ base: 1, lg: 2 }} spacing="xs">
      {charts.map((c) => (
        <TimeChart key={c.title} title={c.title} data={data ?? []} series={c.series} format={c.format} max={c.max} />
      ))}
    </SimpleGrid>
  );
}

export function TimeframePicker({ value, onChange }: { value: Timeframe; onChange: (t: Timeframe) => void }) {
  return (
    <SegmentedControl
      size="xs"
      value={value}
      onChange={(v) => onChange(v as Timeframe)}
      data={["hour", "day", "week", "month", "year"].map((v) => ({ value: v, label: v }))}
    />
  );
}

function Frame({ children, tf, setTf }: { children: React.ReactNode; tf: Timeframe; setTf: (t: Timeframe) => void }) {
  return (
    <>
      <Group justify="flex-end" mb="xs">
        <TimeframePicker value={tf} onChange={setTf} />
      </Group>
      {children}
    </>
  );
}

export function NodeRRD({ node }: { node: string }) {
  const [tf, setTf] = useState<Timeframe>("hour");
  const q = $api.useQuery("get", "/nodes/{node}/rrddata", { params: { path: { node }, query: { timeframe: tf } } }, { refetchInterval: 30_000 });
  return (
    <Frame tf={tf} setTf={setTf}>
      <RRDGraphs data={q.data as RRDPoint[] | undefined} />
    </Frame>
  );
}

export function GuestRRD({ node, vmid, type }: { node: string; vmid: number; type: "qemu" | "lxc" }) {
  const [tf, setTf] = useState<Timeframe>("hour");
  const qemu = $api.useQuery(
    "get",
    "/nodes/{node}/qemu/{vmid}/rrddata",
    { params: { path: { node, vmid }, query: { timeframe: tf } } },
    { enabled: type === "qemu", refetchInterval: 30_000 },
  );
  const lxc = $api.useQuery(
    "get",
    "/nodes/{node}/lxc/{vmid}/rrddata",
    { params: { path: { node, vmid }, query: { timeframe: tf } } },
    { enabled: type === "lxc", refetchInterval: 30_000 },
  );
  const data = (type === "qemu" ? qemu.data : lxc.data) as RRDPoint[] | undefined;
  return (
    <Frame tf={tf} setTf={setTf}>
      <RRDGraphs data={data} />
    </Frame>
  );
}

export function StorageRRD({ node, storage }: { node: string; storage: string }) {
  const [tf, setTf] = useState<Timeframe>("day");
  const q = $api.useQuery(
    "get",
    "/nodes/{node}/storage/{storage}/rrddata",
    { params: { path: { node, storage }, query: { timeframe: tf } } },
    { refetchInterval: 60_000 },
  );
  return (
    <Frame tf={tf} setTf={setTf}>
      <RRDGraphs data={q.data as RRDPoint[] | undefined} />
    </Frame>
  );
}
