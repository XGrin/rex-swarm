// Package skill embeds the role references shipped with Swarm.
package skill

import _ "embed"

//go:embed references/coordinator.md
var Coordinator string

//go:embed references/worker.md
var Worker string

//go:embed references/verifier.md
var Verifier string
