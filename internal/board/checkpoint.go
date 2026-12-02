package board

// Checkpoint is what a handoff or restart event records about the outgoing
// executor's worktree (§8.3). The board carries only the path and the
// summary; the files themselves stay under the swarm's artifacts directory.
type Checkpoint struct {
	Path          string                `json:"path"`
	Task          string                `json:"task"`
	Attempt       int                   `json:"attempt"`
	Epoch         int                   `json:"epoch"`
	Worker        string                `json:"worker"`
	Worktree      string                `json:"worktree,omitempty"`
	Head          string                `json:"head,omitempty"`
	StatusEntries int                   `json:"status_entries"`
	TrackedFiles  []string              `json:"tracked_files,omitempty"`
	Untracked     []CheckpointUntracked `json:"untracked,omitempty"`
	// Restore tells the next executor how to bring the saved state back.
	Restore string `json:"restore"`
}

// CheckpointUntracked is one untracked file found in the old worktree.
// Oversized, symbolic or otherwise unsafe files are listed with a reason
// instead of being copied.
type CheckpointUntracked struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	Copied bool   `json:"copied"`
	Reason string `json:"reason,omitempty"`
}
