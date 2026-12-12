package protocol

import "embed"

// Schemas holds the protocol schema files under "schema/".
//
//go:embed schema/*.json
var Schemas embed.FS
