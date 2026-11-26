// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

import { lazy, Suspense } from "react";

const CreateVMWizard = lazy(() => import("../pages/vm/CreateVMWizard"));
const CreateCTWizard = lazy(() => import("../pages/ct/CreateCTWizard"));

export type CreateKind = "vm" | "ct";

export function CreateDialogs({ kind, node, onClose }: { kind: CreateKind | null; node?: string; onClose: () => void }) {
  if (!kind) return null;
  return (
    <Suspense fallback={null}>
      {kind === "vm" ? <CreateVMWizard node={node} onClose={onClose} /> : <CreateCTWizard node={node} onClose={onClose} />}
    </Suspense>
  );
}
