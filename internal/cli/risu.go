package cli

import "fmt"

// risuUsage is §19's full tree synopsis (D18: risu carries every command, risuc
// the read-only subset).
const risuUsage = `usage: risu <command> [flags]
commands:
  config validate [--config PATH] [--strict] [--format text|json]
  config show [--config PATH]
  config path [--config PATH]
  db rebuild-intervals [--data DIR] [--config PATH]
  backup --output PATH [--data DIR] [--config PATH]
  probe [--config PATH] [--only GLOB] [--timeout D] [--concurrency N] [--no-groups] [--format text|json]
  status | get ID | history ID
  incidents [--state open|resolved] [--resource ID] [--limit N] [--format text|json]
  incidents show ID [--format text|json]
  incidents ack ID [--format text|json]
  silence [--format text|json]
  silence add ID [--kind monitor|group] [--for DURATION] [--reason TEXT]
  silence remove ID
  version
`

// risu is the operator CLI (§19.2–§19.4). No command writes configuration:
// node-local files remain authoritative (§4.1).
func risu(e env, args []string) int {
	if len(args) == 0 {
		fmt.Fprintf(e.stderr, "risu: a command is required\n%s", risuUsage)
		return ExitUsage
	}
	// A leading --url/--token run is folded into the command's own flags, so
	// both cli.md's `risu --url URL status` and §19.4's `risu status --url URL`
	// work.
	globals, rest := leadingClientGlobals(args)
	if len(rest) == 0 {
		fmt.Fprintf(e.stderr, "risu: a command is required\n%s", risuUsage)
		return ExitUsage
	}
	command, tail := rest[0], rest[1:]
	clientArgs := append(append([]string{}, globals...), tail...)
	switch command {
	case "-h", "--help":
		fmt.Fprint(e.stdout, risuUsage)
		return ExitOK
	case "version":
		fmt.Fprintf(e.stdout, "risu %s\n", BuildVersion())
		return ExitOK
	case "config":
		return risuConfig(e, tail)
	case "db":
		return risuDB(e, tail)
	case "probe":
		return risuProbe(e, tail)
	case "status":
		return runStatus(e, "risu", clientArgs)
	case "get":
		return runGet(e, "risu", clientArgs)
	case "history":
		return runHistory(e, "risu", clientArgs)
	case "backup":
		return risuBackup(e, tail)
	case "incidents":
		return runIncidents(e, "risu", clientArgs)
	case "silence":
		return runSilences(e, "risu", clientArgs)
	}
	fmt.Fprintf(e.stderr, "risu: unknown command %q\n%s", command, risuUsage)
	return ExitUsage
}

// risuConfig is the `risu config` subtree: `validate` (§19.2), `show` and
// `path` (§19.4). All three use the same discovery and the same loader, so the
// command that validates a configuration and the one that renders it cannot
// disagree about what it is (D19).
func risuConfig(e env, args []string) int {
	if len(args) == 0 {
		fmt.Fprint(e.stderr, "risu: config expects a subcommand: validate, show or path\n")
		return ExitUsage
	}
	switch args[0] {
	case "validate":
		return risuConfigValidate(e, args[1:])
	case "show":
		return risuConfigShow(e, args[1:])
	case "path":
		return risuConfigPath(e, args[1:])
	}
	fmt.Fprintf(e.stderr, "risu: unknown subcommand %q for \"risu config\": expected validate, show or path\n", args[0])
	return ExitUsage
}
