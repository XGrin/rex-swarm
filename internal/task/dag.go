// Package task holds task-graph rules that do not depend on board storage.
package task

import (
	"fmt"
	"path"
	"regexp"
	"strings"
)

var idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)

// ValidID reports whether id can be used as a task or member identifier.
func ValidID(id string) bool { return idPattern.MatchString(id) }

// ValidPathGlob reports whether g is a repository-relative path glob: a
// path.Match pattern, optionally ending in "/**" for a whole tree.
func ValidPathGlob(g string) bool {
	if g == "" || strings.HasPrefix(g, "/") || g == ".." || strings.HasPrefix(g, "../") || strings.Contains(g, "/../") {
		return false
	}
	_, err := path.Match(strings.TrimSuffix(g, "/**"), "")
	return err == nil
}

// MatchPath reports whether the repository-relative file matches one of globs.
func MatchPath(globs []string, file string) bool {
	for _, g := range globs {
		if dir, ok := strings.CutSuffix(g, "/**"); ok {
			if ok, _ := path.Match(dir, file); ok {
				return true
			}
			for d := path.Dir(file); d != "."; d = path.Dir(d) {
				if ok, _ := path.Match(dir, d); ok {
					return true
				}
			}
			continue
		}
		if ok, _ := path.Match(g, file); ok {
			return true
		}
	}
	return false
}

// ValidateDeps checks that giving task id the dependency list deps keeps the
// graph a DAG. graph maps every existing task to its current dependencies.
func ValidateDeps(id string, deps []string, graph map[string][]string) error {
	seen := map[string]bool{}
	for _, d := range deps {
		if d == id {
			return fmt.Errorf("task %s depends on itself", id)
		}
		if _, ok := graph[d]; !ok {
			return fmt.Errorf("task %s depends on unknown task %s", id, d)
		}
		if seen[d] {
			return fmt.Errorf("task %s lists dependency %s twice", id, d)
		}
		seen[d] = true
	}
	next := make(map[string][]string, len(graph)+1)
	for k, v := range graph {
		next[k] = v
	}
	next[id] = deps
	if path := findCycle(next); path != nil {
		return fmt.Errorf("dependency cycle: %v", path)
	}
	return nil
}

func findCycle(graph map[string][]string) []string {
	const (
		white = iota
		grey
		black
	)
	color := map[string]int{}
	var stack []string
	var visit func(n string) []string
	visit = func(n string) []string {
		color[n] = grey
		stack = append(stack, n)
		for _, d := range graph[n] {
			switch color[d] {
			case grey:
				for i, s := range stack {
					if s == d {
						return append(append([]string{}, stack[i:]...), d)
					}
				}
			case white:
				if c := visit(d); c != nil {
					return c
				}
			}
		}
		stack = stack[:len(stack)-1]
		color[n] = black
		return nil
	}
	for n := range graph {
		if color[n] == white {
			if c := visit(n); c != nil {
				return c
			}
		}
	}
	return nil
}
