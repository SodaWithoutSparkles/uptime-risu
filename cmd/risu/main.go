// Command risu is the operator CLI (spec §19.2–§19.4).
//
// It is a thin shell: all behaviour lives behind internal entrypoints. Phase 0
// wave 2 wires the real command tree (`internal/cli`).
package main

import (
	"os"

	"github.com/sodawithoutsparkles/uptime-risu/internal/cli"
)

func main() {
	os.Exit(cli.Risu(os.Args[1:]))
}
