// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";

// Dev: proxy /api to a local archmox-proxy HTTP listener (listen.http: 127.0.0.1:8006).
export default defineConfig({
  plugins: [react()],
  build: { outDir: "dist", emptyOutDir: false, sourcemap: false },
  server: { proxy: { "/api": { target: "http://127.0.0.1:8006", ws: true } } },
});
