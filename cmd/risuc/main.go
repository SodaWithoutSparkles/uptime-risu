// Command risuc is the minimal read-only client (spec §19.5).
//
// It is a thin shell: all behaviour lives behind internal entrypoints. Phase 0
// wave 2 wires the real command tree (`internal/cli`).
package main

import (
	"os"

	"github.com/sodawithoutsparkles/uptime-risu/internal/cli"
)

func main() {
	os.Exit(cli.Risuc(os.Args[1:]))
}
