// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

/// <reference types="vitest/config" />
import { writeFileSync } from "node:fs";
import { resolve } from "node:path";
import { defineConfig, type Plugin } from "vite";
import react from "@vitejs/plugin-react";

// dist/ is emptied on every build; keep the tracked placeholder that lets
// `go build` embed web/dist before the UI was ever built.
function keepGitkeep(): Plugin {
  return {
    name: "archmox-keep-gitkeep",
    apply: "build",
    closeBundle() {
      writeFileSync(resolve(__dirname, "dist/.gitkeep"), "");
    },
  };
}

// Modes:
//   default    → production SPA in dist/ (embedded by web/embed.go). Dev server proxies
//                /api to a local archmox-proxy HTTP listener (listen.http: 127.0.0.1:8006).
//   mock       → `npm run dev:mock` / `build:mock`: the API is served in the browser by MSW
//                (src/mocks); mock-public/ provides mockServiceWorker.js.
export default defineConfig(({ mode }) => ({
  plugins: [react(), ...(mode === "mock" ? [] : [keepGitkeep()])],
  publicDir: mode === "mock" ? "mock-public" : false,
  build: {
    outDir: "dist",
    emptyOutDir: true,
    sourcemap: false,
    target: "es2022",
    chunkSizeWarningLimit: 900,
    rollupOptions: {
      output: {
        manualChunks: {
          react: ["react", "react-dom", "react-router"],
          mantine: ["@mantine/core", "@mantine/hooks", "@mantine/notifications"],
          query: ["@tanstack/react-query", "openapi-fetch", "openapi-react-query"],
        },
      },
    },
  },
  server: {
    proxy: mode === "mock" ? undefined : { "/api": { target: "http://127.0.0.1:8006", ws: true } },
  },
  test: {
    environment: "jsdom",
    setupFiles: ["./src/test/setup.ts"],
    include: ["src/**/*.test.{ts,tsx}"],
    css: false,
    testTimeout: 20_000,
    pool: "threads",
  },
}));
