package rex

import (
	"context"
	"strings"
)

// Capture returns at most limit trailing lines of the block's terminal. The
// Monitor uses it only for rate-limit diagnosis, so the read is deliberately
// plain text and bounded after the fact: Rex prints the visible screen and
// scrollback, and callers that need less take the tail.
func (r *Rex) Capture(ctx context.Context, session, block string, limit int) (string, error) {
	args := []string{"capture", "--trim"}
	if session == "" && strings.HasPrefix(block, "block:") {
		session = block
	}
	if session != "" {
		args = append(args, "-s", session)
	}
	args = append(args, "-b", block)
	out, err := r.run(ctx, args...)
	if err != nil {
		return "", err
	}
	text := strings.TrimRight(string(out), "\n")
	if limit <= 0 {
		return text, nil
	}
	lines := strings.Split(text, "\n")
	if len(lines) > limit {
		lines = lines[len(lines)-limit:]
	}
	return strings.Join(lines, "\n"), nil
}
