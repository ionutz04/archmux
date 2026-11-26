// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package server

import "context"

// NopModule implements Module with no-ops. Feature modules embed it and
// override what they need; skeleton modules use it as-is.
type NopModule struct{ ModName string }

func (m NopModule) Name() string                    { return m.ModName }
func (NopModule) Init(context.Context, *Deps) error { return nil }
func (NopModule) Routes(Router)                     {}
func (NopModule) Start(context.Context) error       { return nil }
func (NopModule) Stop(context.Context) error        { return nil }
