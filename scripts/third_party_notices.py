"""Print release notices after building the panel and the Linux binaries."""

import os
from pathlib import Path
import subprocess


def go(*args, **env):
    return subprocess.check_output(["go", *args], text=True, env={**os.environ, **env}).strip()


def module_notices(name, directory):
    files = sorted(p for p in directory.iterdir()
                   if p.is_file() and p.name.upper().startswith(("LICENSE", "NOTICE", "COPYING")))
    if not any(p.name.upper().startswith(("LICENSE", "COPYING")) for p in files):
        raise SystemExit(f"Missing license for {name}")
    for path in files:
        print(f"\n--- {name} / {path.name} ---\n")
        print(path.read_text(encoding="utf-8").rstrip())


def main():
    panel = Path("panel/dist/THIRD_PARTY_NOTICES.txt").read_text()
    for package in ("react", "react-dom", "scheduler"):
        if (Path("panel/node_modules") / package / "LICENSE").read_text().strip() not in panel:
            raise SystemExit(f"Update panel notices for {package}")
    print(panel)
    module_notices("Go runtime and standard library", Path(go("env", "GOROOT")))

    # Only dependencies used by our commands on either release architecture.
    template = "{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}} {{.Dir}}{{end}}{{end}}"
    modules = set()
    for arch in ("amd64", "arm64"):
        rows = go("list", "-deps", "-f", template, "./cmd/...",
                  GOOS="linux", GOARCH=arch, CGO_ENABLED="0")
        modules.update(rows.splitlines())
    for row in sorted(modules):
        name, version, directory = row.split(" ", 2)
        module_notices(f"{name} {version}", Path(directory))


if __name__ == "__main__":
    main()
