#!/usr/bin/env python3
"""Apply one version number everywhere the project records it.

This script is invoked by `.github/workflows/release.yml`, which is the sole
writer of `version.txt`. Humans must not hand-edit `version.txt` (or the other
targets below): a release is made by running this script and committing the
result, so that every recorded version moves together.

Usage:
    python3 scripts/bump_version.py VERSION [--root DIR]

VERSION is `MAJOR.MINOR.PATCH`, with or without a leading `v`, optionally
followed by `-(alpha|beta|rc).N` -- the same tag set as `cliff.toml`'s
`tag_pattern`. MAJOR, MINOR and PATCH have no leading zeros
(`0`, or `1`-`9` then digits), so `0.3.0`, `v1.2.3` and `1.0.0-rc.1` are valid
but `01.2.3`, `1.2.03` and `1.2.3-extra` are not; the prerelease counter is
any run of digits, so `1.2.3-rc.01` is accepted too.

Targets rewritten (and nothing else):
    version.txt              the whole file, exactly "<version>\\n"
    panel/package.json       the single top-level "version" entry
    panel/package-lock.json  lockfile and root package versions
    internal/cli/cli.go      `Version = "..."` in the build-info var block
    docs/**/*.md             the `version:` line of an existing front matter

Files are read and rewritten as UTF-8 bytes, so everything outside the matched
value -- indentation, key order, line endings, trailing newline -- is preserved.
A repository whose expected patterns are missing or duplicated is a corrupted
state, so the script fails before writing anything rather than skipping.
"""

import argparse
import json
import re
import sys
from pathlib import Path

# MAJOR.MINOR.PATCH with an optional -(alpha|beta|rc).N prerelease; major,
# minor and patch have no leading zeros, the prerelease counter is any digits.
# Same set as cliff.toml's tag_pattern, minus the leading "v", which is
# stripped before matching.
SEMVER = re.compile(
    r"(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)"
    r"(-(alpha|beta|rc)\.[0-9]+)?"
)

# Top-level "version": "..." entry of panel/package.json. Leading whitespace is
# restricted to spaces/tabs so the match cannot reach into the previous line.
PACKAGE_VERSION = re.compile(r'^([ \t]*"version"[ \t]*:[ \t]*)"([^"]*)"', re.MULTILINE)

# Build-info assignment in internal/cli/cli.go.
CLI_VERSION = re.compile(r'^([ \t]*Version[ \t]*=[ \t]*)"([^"]*)"', re.MULTILINE)

# A `version:` line inside a docs/**/*.md front matter.
DOC_VERSION = re.compile(r"^(version:[ \t]*)(.*)$")


class RepoStateError(Exception):
    """The repository does not look the way this script requires."""


class Edit:
    """One file's pending version change."""

    __slots__ = ("path", "display", "old_value", "old_text", "new_text")

    def __init__(self, path, root, old_value, old_text, new_text):
        self.path = path
        self.display = path.relative_to(root).as_posix()
        self.old_value = old_value
        self.old_text = old_text
        self.new_text = new_text

    @property
    def changed(self):
        return self.new_text != self.old_text


def read_text(path):
    """Return the file's text, decoded as UTF-8, without normalising anything."""
    try:
        return path.read_bytes().decode("utf-8")
    except FileNotFoundError:
        raise RepoStateError(f"{path}: file is missing") from None
    except UnicodeDecodeError as exc:
        raise RepoStateError(f"{path}: not valid UTF-8 ({exc.reason})") from None


def plan_version_txt(root, version):
    path = root / "version.txt"
    text = read_text(path)
    old = text.strip()
    if not old:
        raise RepoStateError("version.txt: empty; expected the current version")
    return Edit(path, root, old, text, version + "\n")


def plan_package_json(root, version):
    path = root / "panel" / "package.json"
    text = read_text(path)
    matches = list(PACKAGE_VERSION.finditer(text))
    if len(matches) != 1:
        raise RepoStateError(
            f"panel/package.json: expected exactly one top-level \"version\" "
            f"entry, found {len(matches)}"
        )
    match = matches[0]
    start, end = match.span(0)
    # Replace only the quoted value, keeping the prefix and the rest of the line.
    new_text = (
        text[: start + len(match.group(1))]
        + f'"{version}"'
        + text[end:]
    )
    return Edit(path, root, match.group(2), text, new_text)


def plan_package_lock(root, version):
    path = root / "panel" / "package-lock.json"
    text = read_text(path)
    try:
        lock = json.loads(text)
        previous = lock["version"]
        if lock["packages"][""]["version"] != previous:
            raise RepoStateError("panel/package-lock.json: inconsistent root versions")
        lock["version"] = lock["packages"][""]["version"] = version
    except (KeyError, TypeError, ValueError) as exc:
        raise RepoStateError("panel/package-lock.json: invalid npm lockfile") from exc
    # npm writes two-space JSON. Avoid unrelated formatting changes by replacing
    # only the two version strings and checking the resulting object.
    updated = text.replace(f'"version": "{previous}"', f'"version": "{version}"', 2)
    if json.loads(updated) != lock:
        raise RepoStateError("panel/package-lock.json: cannot locate both root versions")
    return Edit(path, root, previous, text, updated)


def plan_cli_go(root, version):
    path = root / "internal" / "cli" / "cli.go"
    text = read_text(path)
    matches = list(CLI_VERSION.finditer(text))
    if len(matches) != 1:
        raise RepoStateError(
            f"internal/cli/cli.go: expected exactly one `Version = \"...\"` "
            f"assignment, found {len(matches)}"
        )
    match = matches[0]
    start, end = match.span(0)
    new_text = (
        text[: start + len(match.group(1))]
        + f'"{version}"'
        + text[end:]
    )
    return Edit(path, root, match.group(2), text, new_text)


def split_ending(line):
    """Split a line into (body, line ending) without touching either."""
    body = line.rstrip("\r\n")
    return body, line[len(body):]


def plan_docs(root, version):
    """Plan the docs/**/*.md front-matter edits, sorted, skipping files without one."""
    docs = root / "docs"
    if not docs.is_dir():
        raise RepoStateError("docs: directory is missing")

    edits = []
    for path in sorted(docs.rglob("*.md")):
        if not path.is_file():
            continue
        text = read_text(path)
        lines = text.splitlines(keepends=True)
        if not lines or split_ending(lines[0])[0] != "---":
            continue

        end = None
        for index in range(1, len(lines)):
            if split_ending(lines[index])[0] == "---":
                end = index
                break
        if end is None:
            raise RepoStateError(
                f"{path.relative_to(root).as_posix()}: front matter is not terminated"
            )

        hits = []
        for index in range(1, end):
            body, _ = split_ending(lines[index])
            match = DOC_VERSION.match(body)
            if match:
                hits.append((index, match))
        if not hits:
            # Front matter without a version line is left alone, not extended.
            continue
        if len(hits) > 1:
            raise RepoStateError(
                f"{path.relative_to(root).as_posix()}: expected at most one "
                f"`version:` line in the front matter, found {len(hits)}"
            )

        index, match = hits[0]
        old_value = match.group(2).strip()
        _, ending = split_ending(lines[index])
        new_line = match.group(1) + version + ending
        new_text = "".join(lines[:index]) + new_line + "".join(lines[index + 1:])
        edits.append(Edit(path, root, old_value, text, new_text))

    return edits


def collect_edits(root, version):
    """Plan every change (or raise RepoStateError) before anything is written."""
    edits = [
        plan_version_txt(root, version),
        plan_package_json(root, version),
        plan_package_lock(root, version),
        plan_cli_go(root, version),
    ]
    edits.extend(plan_docs(root, version))
    return edits


def main(argv=None):
    parser = argparse.ArgumentParser(
        prog="bump_version.py",
        description="Apply one version everywhere it is recorded (release workflow only).",
    )
    parser.add_argument(
        "version",
        help=(
            "MAJOR.MINOR.PATCH[-alpha.N|-beta.N|-rc.N]; major/minor/patch have "
            "no leading zeros; optional leading 'v'"
        ),
    )
    parser.add_argument(
        "--root",
        default=".",
        metavar="DIR",
        help="repository root to operate on (default: current directory)",
    )
    args = parser.parse_args(argv)

    candidate = args.version[1:] if args.version.startswith("v") else args.version
    if not SEMVER.fullmatch(candidate):
        print(
            f"error: invalid version {args.version!r}: expected "
            "MAJOR.MINOR.PATCH[-alpha.N|-beta.N|-rc.N]; major/minor/patch have "
            "no leading zeros; e.g. 0.3.0, 1.2.3, v1.0.0-rc.1",
            file=sys.stderr,
        )
        return 2

    root = Path(args.root)
    if not root.is_dir():
        print(f"error: --root {args.root!r} is not a directory", file=sys.stderr)
        return 2

    try:
        edits = collect_edits(root, candidate)
    except RepoStateError as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 1

    if not any(edit.changed for edit in edits):
        print(f"unchanged {candidate}")
        return 0

    for edit in edits:
        if edit.changed:
            edit.path.write_bytes(edit.new_text.encode("utf-8"))
            print(f"{edit.display}: {edit.old_value} -> {candidate}")
        else:
            print(f"{edit.display}: unchanged")
    return 0


if __name__ == "__main__":
    sys.exit(main())
