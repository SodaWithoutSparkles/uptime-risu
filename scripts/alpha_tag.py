"""Choose a tag for a CI-approved main commit in the current alpha series."""

import re
import subprocess
from pathlib import Path

ALPHA = re.compile(r"v((?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*))-alpha\.([1-9][0-9]*)")


def next_tag(version, tags, at_head):
    current = "v" + version
    match = ALPHA.fullmatch(current)
    if not match:
        raise ValueError("version.txt must contain an alpha version such as 0.4.0-alpha.1")
    series, number = match.groups()
    if any(tag == f"v{series}" or tag.startswith((f"v{series}-beta.", f"v{series}-rc.")) for tag in tags):
        raise ValueError(f"v{series} has moved past alpha")
    releases = {tag for tag in tags if tag.startswith(f"v{series}-alpha.") and ALPHA.fullmatch(tag)}
    if not releases:
        if number != "1":
            raise ValueError("the first tag in an alpha series must be alpha.1")
        return current

    latest = max(releases, key=lambda tag: int(tag.rsplit(".", 1)[1]))
    if current != latest:
        raise ValueError(f"version.txt and latest alpha tag {latest} disagree; merge main into dev")
    if current in at_head:
        return None  # Running CI again on an already tagged commit.
    return f"v{series}-alpha.{int(number) + 1}"


def git_tags(*args):
    return subprocess.check_output(["git", "tag", *args], text=True).splitlines()


if __name__ == "__main__":
    try:
        tag = next_tag(Path("version.txt").read_text().strip(), git_tags(), git_tags("--points-at", "HEAD"))
    except ValueError as error:
        raise SystemExit(str(error))
    if tag:
        print(tag)
