# Contributing to uptime-risu

During the alpha, a small example that reproduces a problem is especially
useful. Reports about confusing setup steps and missing documentation are
welcome too.

## Report a problem

For suspected vulnerabilities or exposed credentials, follow the
[security policy](SECURITY.md) and report privately.

For other bugs, [search existing issues](https://github.com/sodawithoutsparkles/uptime-risu/issues)
before [opening a report](https://github.com/sodawithoutsparkles/uptime-risu/issues/new/choose).
Include the output of `risud -version` or `risu version`, your platform, and
the smallest set of steps that reproduces the problem. For dashboard issues,
include the browser version and whether you use the embedded or standalone panel.

Use made-up names and targets such as `example.com`. Remove credentials,
webhook URLs, internal hostnames, IP addresses, and personal paths from
snippets and screenshots. Keep production configs, databases, backups, and
raw logs private.

## Build and test

Use Linux, Git, Make, Go as specified in [go.mod](go.mod), and Bun 1.3.14 or
later. From your clone, start a branch from `dev`.

```sh
git switch -c fix/my-change origin/dev
bun install --frozen-lockfile --cwd panel
make panel
make build
```

The daemon embeds `panel/dist`. Run `make panel` again after changing the
[embedded panel](panel/README.md). The separate `new_panel/` directory is
outside this build.

Run the checks relevant to your changes. The [CI workflow](.github/workflows/ci.yml)
lists the full set, including race checks.

```sh
bun run --cwd panel test
gofmt -l ./cmd ./internal ./panel
go vet ./...
go test -count=1 ./...
```

Format any Go files listed by `gofmt`. For documentation changes, check the
links and try the commands you changed with disposable data.

## Open a pull request

- Target **dev**. Maintainers promote tested changes from `dev` to `main`.
- Describe the user-visible effect and how you tested it. Include a regression
  test for bug fixes when practical.
- Use a short conventional commit title such as `fix(panel): refresh expired silences`.
- Update the [documentation](docs/README.md) when behavior changes. Flag any
  configuration or database migration and describe how to recover.
- Leave version bumps to the release workflow.

See [CONTRIBUTORS.md](CONTRIBUTORS.md) for project credits and
[LICENSE](LICENSE) for the Apache 2.0 license.
