// Command risud is the uptime-risu daemon (spec §19.1).
//
// It is a thin shell: all behaviour lives behind internal entrypoints. Phase 0
// wave 2 wires the real flag-driven command tree (`internal/cli`).
package main

import (
	"os"

	"github.com/sodawithoutsparkles/uptime-risu/internal/cli"
)

func main() {
	os.Exit(cli.Risud(os.Args[1:]))
}
