// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { StrictMode } from "react";
import { createRoot } from "react-dom/client";
import "@mantine/core/styles.css";
import "@mantine/notifications/styles.css";
import "./styles.css";
import { App } from "./App";

async function start() {
  // `npm run dev:mock` / `build:mock`: serve the API from MSW (src/mocks) in the browser.
  if (import.meta.env.MODE === "mock") {
    const { startMockWorker } = await import("./mocks/browser");
    await startMockWorker();
  }
  createRoot(document.getElementById("root")!).render(
    <StrictMode>
      <App />
    </StrictMode>,
  );
}

void start();
