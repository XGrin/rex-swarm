// Package skill embeds the role references shipped with Swarm.
package skill

import _ "embed"

//go:embed rex-swarm/references/coordinator.md
var Coordinator string

//go:embed rex-swarm/references/worker.md
var Worker string

//go:embed rex-swarm/references/verifier.md
var Verifier string
