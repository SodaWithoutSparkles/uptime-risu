// Package cli holds the command tree shared by risud, risu and risuc (§19, D18).
//
// `risud` is flag-driven and takes no subcommands (§19.1); `risu` carries the
// full tree of §19.2–§19.4; `risuc` carries the read-only subset of §19.5.
//
// `risu config validate` and `risud -check` share one loader: both call
// config.Load, so there is no second validation path that could drift (§19.2,
// D19). Neither starts a daemon, opens the database, or makes a network request.
//
// Exit codes are cli.md's four and are stable across all three executables. No
// function here calls os.Exit: each entrypoint returns its code, the thin main
// in cmd/ exits with it, and tests call the entrypoints directly.
package cli

import (
	"fmt"
	"io"
	"os"
	"strings"
)

// Version is the base version stamped from version.txt at build time.
var (
	Version = "0.4.0-alpha.4"
	Commit  = "" // short commit hash; empty for plain `go build` / `go test`
	Dirty   = "" // "1" when the working tree was modified at build time
	Nightly = "" // "1" when built with the nightly marker
)

// BuildVersion returns the full version stamp
// "v{Version} - {Commit}[-dirty][ [nightly]]"; the commit part is omitted
// when Commit is empty. Because -dirty attaches to the commit, it is omitted
// too when Commit is empty.
func BuildVersion() string {
	var b strings.Builder
	b.WriteString("v")
	b.WriteString(Version)
	if Commit != "" {
		b.WriteString(" - ")
		b.WriteString(Commit)
		if Dirty != "" {
			b.WriteString("-dirty")
		}
	}
	if Nightly != "" {
		b.WriteString(" [nightly]")
	}
	return b.String()
}

// Exit codes, cli.md "Exit codes". They are stable across all three executables.
const (
	// ExitOK is success.
	ExitOK = 0
	// ExitFailure is a runtime failure: a check failed, or a resource is DOWN.
	// For `risu config validate` it is also "the configuration is invalid".
	ExitFailure = 1
	// ExitUsage is a usage or configuration error, including a configuration
	// that could not be read at all.
	ExitUsage = 2
	// ExitAuth is an authentication, authorization, or network error. It is
	// also what a command that cannot reach the daemon API exits with (§16,
	// §19.5).
	ExitAuth = 3
)

// env is one invocation's outside world: the streams it writes and the
// environment, working directory and filesystem lookups discovery performs.
//
// Commands take it as a parameter instead of reading the process globals, so a
// test drives the real code paths — fixtures, exit codes, rendered output —
// rather than a re-implementation of them.
type env struct {
	stdout io.Writer
	stderr io.Writer
	getenv func(string) string
	getwd  func() (string, error)
	stat   func(string) (os.FileInfo, error)
}

// newEnv returns the environment of a real invocation.
func newEnv() env {
	return env{
		stdout: os.Stdout,
		stderr: os.Stderr,
		getenv: os.Getenv,
		getwd:  os.Getwd,
		stat:   os.Stat,
	}
}

// Risud is the `risud` entrypoint (§19.1). It returns the process exit code.
func Risud(args []string) int { return risud(newEnv(), args) }

// Risu is the `risu` entrypoint (§19.2–§19.4). It returns the process exit code.
func Risu(args []string) int { return risu(newEnv(), args) }

// Risuc is the `risuc` entrypoint (§19.5). It returns the process exit code.
func Risuc(args []string) int { return risuc(newEnv(), args) }

// plural renders "1 monitor" / "2 monitors" for the summary lines cli.md fixes,
// e.g. "risu: 47 monitors, 9 groups, 3 notification routes" and "1 warning
// suppressed".
func plural(n int, noun string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, noun)
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// orUnset renders an unset flag value in diagnostics addressed to an operator,
// so "not given" cannot be mistaken for an empty answer.
func orUnset(value string) string {
	if value == "" {
		return "(unset)"
	}
	return value
}
