// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { API_BASE, toApiError, unsafeHeaders } from "../api/client";
import type { TaskRef } from "../api/types";

export interface UploadParams {
  node: string;
  storage: string;
  content: "iso" | "vztmpl" | "snippets" | "import";
  file: File;
  checksum?: string;
  checksumAlgorithm?: "sha256" | "sha512";
}

/**
 * POST /nodes/{node}/storage/{storage}/upload (multipart). Uses XHR rather than
 * fetch to report upload progress for multi-GB ISO images.
 */
export function uploadFile(p: UploadParams, onProgress?: (fraction: number) => void, signal?: AbortSignal): Promise<TaskRef> {
  return new Promise((resolve, reject) => {
    const form = new FormData();
    form.append("content", p.content);
    if (p.checksum) {
      form.append("checksum", p.checksum);
      form.append("checksum_algorithm", p.checksumAlgorithm ?? "sha256");
    }
    // The file part last so the server can validate the small fields before streaming.
    form.append("filename", p.file, p.file.name);
    const xhr = new XMLHttpRequest();
    xhr.open("POST", `${API_BASE}/nodes/${encodeURIComponent(p.node)}/storage/${encodeURIComponent(p.storage)}/upload`);
    for (const [k, v] of Object.entries(unsafeHeaders())) xhr.setRequestHeader(k, v);
    xhr.setRequestHeader("Accept", "application/json");
    xhr.withCredentials = true;
    xhr.upload.onprogress = (e) => {
      if (e.lengthComputable) onProgress?.(e.loaded / e.total);
    };
    xhr.onload = async () => {
      const res = new Response(xhr.responseText || null, { status: xhr.status, headers: { "Content-Type": xhr.getResponseHeader("Content-Type") ?? "application/json" } });
      if (xhr.status >= 200 && xhr.status < 300) {
        try {
          resolve(JSON.parse(xhr.responseText) as TaskRef);
        } catch {
          resolve({ upid: "" });
        }
      } else reject(await toApiError(res));
    };
    xhr.onerror = () => reject(new Error("upload failed: network error"));
    xhr.onabort = () => reject(new Error("upload aborted"));
    signal?.addEventListener("abort", () => xhr.abort());
    xhr.send(form);
  });
}
