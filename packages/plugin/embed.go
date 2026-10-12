// Package pluginfs embeds the OpenCode plugin sources so the controller can
// seed them directly into workspace pods via a ConfigMap — no npm registry,
// no publish step, plugin version always in lockstep with the controller.
package pluginfs

import "embed"

//go:embed src/index.ts src/types.ts pod-package.json
var Files embed.FS
