// Command swarm is the single entry point agents and the coordinator use to
// read and write the swarm blackboard.
package main

import (
	"os"
)

func main() {
	os.Exit(run(os.Args[1:], os.Getenv, os.Stdout, os.Stderr))
}
