package cli

import (
	"errors"
	"flag"
	"fmt"

	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
)

// validateUsage is §19.2's synopsis, which cli.md repeats.
const validateUsage = "usage: risu config validate [--config PATH] [--strict] [--format text|json]\n"

// risuConfigValidate implements `risu config validate` (§19.2).
//
// It parses, resolves and validates the complete configuration through
// config.Load — the same loader and validator `risud` startup uses, by
// construction, so there is no second validation path that could drift (§19.2,
// D19). It starts no daemon, opens no database, makes no network request and
// sends no notification (§19.2).
func risuConfigValidate(e env, args []string) int {
	fs := flag.NewFlagSet("risu config validate", flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	fs.Usage = func() { fmt.Fprint(fs.Output(), validateUsage) }

	var (
		configPath string
		strict     bool
		format     string
	)
	fs.StringVar(&configPath, "config", "", "configuration file or directory (default: the cli.md discovery order)")
	fs.BoolVar(&strict, "strict", false, "treat warnings as errors")
	fs.StringVar(&format, "format", formatText, "output format: text or json")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(e.stderr, "risu: unexpected argument %q\n%s", fs.Arg(0), validateUsage)
		return ExitUsage
	}
	if format != formatText && format != formatJSON {
		// cli.md's table fixes these two formats: an unknown one is a usage
		// error, never a silent fallback to text.
		fmt.Fprintf(e.stderr, "risu: unknown format %q, expected %s or %s\n%s",
			format, formatText, formatJSON, validateUsage)
		return ExitUsage
	}

	path, err := e.discoverConfig(configPath)
	if err != nil {
		fmt.Fprintf(e.stderr, "risu: %v\n", err)
		return ExitUsage
	}

	// §19.2: the same loader and validator as daemon startup. Options.Strict is
	// passed for intent only — --strict is this command's exit-code policy and
	// deliberately does not change what the loader reports (config.Options).
	_, diags := config.Load(path, config.Options{Strict: strict})

	if format == formatJSON {
		renderJSON(e.stdout, diags)
	} else {
		renderDiagnostics(e.stdout, validateSummary(countsOf(diags.Counts)), diags)
	}
	return validateExit(diags, strict)
}
