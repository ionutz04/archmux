// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { useMemo, useState } from "react";
import { Box, Group, Paper, Text } from "@mantine/core";
import type { RRDPoint } from "../../api/types";

export interface Series {
  key: string;
  label: string;
  color: string;
}

const W = 600;
const H = 160;
const PAD = { l: 56, r: 8, t: 8, b: 20 };

/** Lightweight SVG time-series chart (no chart library; keeps the bundle small). */
export function TimeChart({
  title,
  data,
  series,
  format = (v) => v.toFixed(2),
  max,
}: {
  title: string;
  data: RRDPoint[];
  series: Series[];
  format?: (v: number) => string;
  max?: number;
}) {
  const [hover, setHover] = useState<number | null>(null);
  const pts = useMemo(() => data.filter((d) => typeof d.time === "number").sort((a, b) => a.time! - b.time!), [data]);
  const { x0, x1, yMax } = useMemo(() => {
    const xs = pts.map((p) => p.time!);
    let m = max ?? 0;
    if (max === undefined) for (const p of pts) for (const s of series) m = Math.max(m, p[s.key] ?? 0);
    return { x0: Math.min(...xs), x1: Math.max(...xs), yMax: m > 0 ? m * (max === undefined ? 1.1 : 1) : 1 };
  }, [pts, series, max]);
  const sx = (t: number) => PAD.l + ((t - x0) / Math.max(1, x1 - x0)) * (W - PAD.l - PAD.r);
  const sy = (v: number) => H - PAD.b - (v / yMax) * (H - PAD.t - PAD.b);
  const path = (key: string) => {
    let d = "";
    let pen = false;
    for (const p of pts) {
      const v = p[key];
      if (v === undefined || v === null || Number.isNaN(v)) {
        pen = false;
        continue;
      }
      d += `${pen ? "L" : "M"}${sx(p.time!).toFixed(1)},${sy(v).toFixed(1)}`;
      pen = true;
    }
    return d;
  };
  const hp = hover !== null ? pts[hover] : undefined;
  const ticks = [0, 0.5, 1].map((f) => f * yMax);
  const timeLabel = (t: number) => {
    const d = new Date(t * 1000);
    return x1 - x0 > 2 * 86400 ? d.toLocaleDateString() : d.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" });
  };
  return (
    <Paper withBorder p="xs">
      <Group justify="space-between" mb={4}>
        <Text size="sm" fw={600}>
          {title}
        </Text>
        <Group gap="sm">
          {series.map((s) => (
            <Group key={s.key} gap={4}>
              <Box w={10} h={10} bg={s.color} style={{ borderRadius: 2 }} />
              <Text size="xs">
                {s.label}
                {hp && hp[s.key] !== undefined ? `: ${format(hp[s.key]!)}` : ""}
              </Text>
            </Group>
          ))}
        </Group>
      </Group>
      {pts.length < 2 ? (
        <Text size="xs" c="dimmed" h={H / 2}>
          No data yet
        </Text>
      ) : (
        <svg
          viewBox={`0 0 ${W} ${H}`}
          width="100%"
          role="img"
          aria-label={title}
          onMouseLeave={() => setHover(null)}
          onMouseMove={(e) => {
            const rect = e.currentTarget.getBoundingClientRect();
            const x = ((e.clientX - rect.left) / rect.width) * W;
            const t = x0 + ((x - PAD.l) / (W - PAD.l - PAD.r)) * (x1 - x0);
            let best = 0;
            for (let i = 1; i < pts.length; i++) if (Math.abs(pts[i].time! - t) < Math.abs(pts[best].time! - t)) best = i;
            setHover(best);
          }}
        >
          {ticks.map((v) => (
            <g key={v}>
              <line x1={PAD.l} x2={W - PAD.r} y1={sy(v)} y2={sy(v)} stroke="var(--mantine-color-default-border)" strokeWidth={0.5} />
              <text x={PAD.l - 4} y={sy(v) + 3} fontSize={9} textAnchor="end" fill="var(--mantine-color-dimmed)">
                {format(v)}
              </text>
            </g>
          ))}
          <text x={PAD.l} y={H - 4} fontSize={9} fill="var(--mantine-color-dimmed)">
            {timeLabel(x0)}
          </text>
          <text x={W - PAD.r} y={H - 4} fontSize={9} textAnchor="end" fill="var(--mantine-color-dimmed)">
            {timeLabel(x1)}
          </text>
          {series.map((s) => (
            <path key={s.key} d={path(s.key)} fill="none" stroke={s.color} strokeWidth={1.5} />
          ))}
          {hp && (
            <>
              <line x1={sx(hp.time!)} x2={sx(hp.time!)} y1={PAD.t} y2={H - PAD.b} stroke="var(--mantine-color-dimmed)" strokeDasharray="2 2" />
              <text x={sx(hp.time!)} y={PAD.t + 8} fontSize={9} textAnchor="middle" fill="var(--mantine-color-text)">
                {new Date(hp.time! * 1000).toLocaleString()}
              </text>
            </>
          )}
        </svg>
      )}
    </Paper>
  );
}
