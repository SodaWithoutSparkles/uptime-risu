"""Choose whether a CI-approved main commit should publish the version.txt alpha tag."""

import re
import subprocess
from pathlib import Path

ALPHA = re.compile(r"v((?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*))-alpha\.([1-9][0-9]*)")


def next_tag(version, tags):
    current = "v" + version
    match = ALPHA.fullmatch(current)
    if not match:
        raise ValueError("version.txt must contain an alpha version such as 0.4.0-alpha.2")
    series, number = match.groups()
    if any(tag == f"v{series}" or tag.startswith((f"v{series}-beta.", f"v{series}-rc.")) for tag in tags):
        raise ValueError(f"v{series} has moved past alpha")
    if current in tags:
        return None  # Already tagged: non-release commit or CI rerun.
    releases = [
        int(m.group(2))
        for tag in tags
        if tag.startswith(f"v{series}-alpha.") and (m := ALPHA.fullmatch(tag))
    ]
    if releases and int(number) < max(releases):
        raise ValueError(f"version.txt {current} is behind latest alpha tag v{series}-alpha.{max(releases)}")
    return current


def git_tags(*args):
    return subprocess.check_output(["git", "tag", *args], text=True).splitlines()


if __name__ == "__main__":
    try:
        tag = next_tag(Path("version.txt").read_text().strip(), git_tags())
    except ValueError as error:
        raise SystemExit(str(error))
    if tag:
        print(tag)
