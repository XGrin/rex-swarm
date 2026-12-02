package task

import "testing"

func TestMatchPath(t *testing.T) {
	globs := []string{"src/**", "*.md", "cmd/*/main.go"}
	for file, want := range map[string]bool{
		"src/a.go":          true,
		"src/x/y/z.go":      true,
		"README.md":         true,
		"docs/README.md":    false,
		"cmd/swarm/main.go": true,
		"cmd/swarm/cli.go":  false,
		"srcx/a.go":         false,
		"go.mod":            false,
	} {
		if got := MatchPath(globs, file); got != want {
			t.Errorf("%s: %v, want %v", file, got, want)
		}
	}
}
