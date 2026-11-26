// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { useEffect, useState } from "react";
import { api } from "./api/client";

// Placeholder shell (WP-ui replaces it). Shows who you are and the version.
export function App() {
  const [info, setInfo] = useState<string>("loading…");
  useEffect(() => {
    Promise.all([api("GET", "/version"), api("GET", "/access/me")])
      .then(([v, me]) => setInfo(`archmox ${v.version} on ${v.node}, signed in as ${me.userid} (${me.method})`))
      .catch((e) => setInfo(`not signed in: ${e}`));
  }, []);
  return (
    <main style={{ fontFamily: "system-ui", padding: 24 }}>
      <h1>archmox</h1>
      <p>{info}</p>
    </main>
  );
}
