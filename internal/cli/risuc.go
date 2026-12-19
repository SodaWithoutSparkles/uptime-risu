package cli

import "fmt"

// risucUsage is §19.5's synopsis: the read-only subset of the shared tree, with
// no administrative command.
const risucUsage = "usage: risuc <command> [flags]\ncommands: status, get ID, uptime ID, summary, watch\n"

// risuc is the minimal read-only client (§19.5).
//
// It contains no administrative command and no command that writes
// configuration or state (D18): every command it has reads the daemon's
// snapshot or history and prints it. An unknown command — including one `risu`
// carries, such as `incidents` or `silence` — is a usage error, never a silent
// pass-through.
func risuc(e env, args []string) int {
	if len(args) == 0 {
		fmt.Fprintf(e.stderr, "risuc: a command is required\n%s", risucUsage)
		return ExitUsage
	}
	// Both cli.md's `risuc --url URL summary` and §19.5's `risuc summary --url
	// URL` are accepted.
	globals, rest := leadingClientGlobals(args)
	if len(rest) == 0 {
		fmt.Fprintf(e.stderr, "risuc: a command is required\n%s", risucUsage)
		return ExitUsage
	}
	command := rest[0]
	commandArgs := append(append([]string{}, globals...), rest[1:]...)
	switch command {
	case "-h", "--help":
		fmt.Fprint(e.stdout, risucUsage)
		return ExitOK
	case "status":
		return runStatus(e, "risuc", commandArgs)
	case "get":
		return runGet(e, "risuc", commandArgs)
	case "uptime":
		return runHistory(e, "risuc", commandArgs)
	case "summary":
		return runSummary(e, "risuc", commandArgs)
	case "watch":
		return runWatch(e, "risuc", commandArgs)
	}
	fmt.Fprintf(e.stderr, "risuc: unknown command %q\n%s", command, risucUsage)
	return ExitUsage
}
