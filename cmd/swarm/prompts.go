package main

import (
	"fmt"
	"strings"

	"rex-swarm/internal/board"
	"rex-swarm/skills"
)

const memberPromptFooter = "Write to the board and manage members through swarm. Use swarm commands instead of calling the Rex CLI or sending input to other terminals. End the turn after handling the current events and wait for Monitor. Write reports in the task or user's language."

// rolePrompt combines the delivery-specific context with one embedded role
// reference. The skill entry point links to the same reference files.
func rolePrompt(s *board.State, m *board.Member, delivery int64, logs, command string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Use %s for all swarm commands. First, run swarm ack --delivery %d.\n", command, delivery)
	var instructions string
	switch m.Role {
	case board.RoleWorker:
		fmt.Fprintf(&b, "You are Swarm Worker %s. Your worktree is %s and task branch is swarm/%s/<task>.\n", m.ID, m.Worktree, s.Swarm.ID)
		instructions = skill.Worker
	case board.RoleVerifier:
		fmt.Fprintf(&b, "You are Swarm Verifier %s. Worktree %s is checked out at evidence.head_commit.\n", m.ID, m.Worktree)
		instructions = skill.Verifier
	case board.RoleCoordinator:
		fmt.Fprintf(&b, "You are the Swarm Coordinator. Goal: %s. Repository: %s. Target branch: %s. Use messages and tasks. Read full briefs with swarm inbox --delivery %d --full.\n",
			s.Swarm.Goal, s.Swarm.Repo, s.Swarm.TargetBranch, delivery)
		instructions = skill.Coordinator
	default:
		return ""
	}
	fmt.Fprintf(&b, "Member log directory: %s.\n\n%s\n\n%s", logs, strings.TrimSpace(instructions), memberPromptFooter)
	return b.String()
}

// compactCoordinatorPrompt keeps the selection rules from the first paragraph
// of the coordinator reference in repeat wakeups.
func compactCoordinatorPrompt(delivery int64, logs, command string) string {
	pools, _, _ := strings.Cut(skill.Coordinator, "\n\n")
	return fmt.Sprintf("Use %s for all swarm commands. First, run swarm ack --delivery %d. Use messages and tasks, or run swarm inbox --delivery %d --full for details. %s Keep temporary files in %s. The user approves delivery. Run swarm teardown after merging. %s",
		command, delivery, delivery, pools, logs, memberPromptFooter)
}
