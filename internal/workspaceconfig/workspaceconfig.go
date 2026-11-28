// Package workspaceconfig embeds the OpenCode config seeded into fresh
// workspace config dirs, so the provider wiring stays in lockstep with the
// controller instead of drifting per workspace.
package workspaceconfig

import _ "embed"

//go:embed opencode.jsonc
var CommandCode string
