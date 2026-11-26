// Package web embeds the built SPA (web/dist, produced by `make web`).
// Owned by WP-ui. The skeleton ships only dist/.gitkeep; the proxy serves a
// placeholder page when index.html is missing.
package web

import "embed"

//go:embed all:dist
var Dist embed.FS
