// Package integrations embeds the bundled integration manifests (SPEC 6.7, F-24).
//
// Every folder <id>/ next to this file holds one integration.json. The pattern is a
// wildcard, so adding an integration needs no Go change and this file names no tool.
package integrations

import "embed"

// FS holds the bundled manifests as <id>/integration.json.
//
//go:embed */*
var FS embed.FS
