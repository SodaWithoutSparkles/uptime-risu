"""Choose whether a CI-approved main commit should publish the version.txt tag."""

import re
import subprocess
from pathlib import Path

RELEASE = re.compile(
    r"v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-(alpha|beta|rc)\.([1-9][0-9]*))?"
)
CHANNEL_ORDER = {"alpha": 0, "beta": 1, "rc": 2, None: 3}


def parse_version_key(tag):
    match = RELEASE.fullmatch(tag)
    if not match:
        return None
    major, minor, patch, channel, counter = match.groups()
    return (int(major), int(minor), int(patch), CHANNEL_ORDER[channel], int(counter) if counter else 0)


def next_tag(version, tags):
    current = "v" + version
    current_key = parse_version_key(current)
    if current_key is None:
        raise ValueError(
            "version.txt must contain a semver version such as 0.4.0-alpha.2, 0.4.0-beta.1, 0.4.0-rc.1, or 0.4.0"
        )
    if current in tags:
        return None  # Already tagged: non-release commit or CI rerun.
    existing = [(key, tag) for tag in tags if (key := parse_version_key(tag)) is not None]
    if existing:
        latest_key, latest_tag = max(existing)
        if current_key < latest_key:
            raise ValueError(f"version.txt {current} is behind latest release tag {latest_tag}")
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
