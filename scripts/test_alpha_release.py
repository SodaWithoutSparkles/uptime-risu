import re
import tomllib
import unittest
from pathlib import Path

from alpha_tag import RELEASE, next_tag
from bump_version import SEMVER, collect_edits


ROOT = Path(__file__).resolve().parents[1]


class AlphaRelease(unittest.TestCase):
    def test_first_tag_all_channels(self):
        for version in ("0.4.0-alpha.1", "0.4.0-alpha.2", "0.4.0-beta.1", "0.4.0-rc.1", "0.4.0"):
            with self.subTest(version=version):
                self.assertEqual(next_tag(version, []), "v" + version)

    def test_existing_tag_is_skipped(self):
        self.assertIsNone(next_tag("0.4.0-alpha.1", ["v0.4.0-alpha.1"]))
        self.assertIsNone(next_tag("0.4.0", ["v0.4.0-rc.1", "v0.4.0"]))

    def test_channel_and_numeric_progression(self):
        tags = ["v0.4.0-alpha.9", "v0.4.0-alpha.10", "v0.3.0", "v-backup"]
        self.assertEqual(next_tag("0.4.0-alpha.11", tags), "v0.4.0-alpha.11")
        self.assertEqual(next_tag("0.4.0-beta.1", tags), "v0.4.0-beta.1")
        self.assertEqual(next_tag("0.4.0-rc.1", [*tags, "v0.4.0-beta.1"]), "v0.4.0-rc.1")
        self.assertEqual(next_tag("0.4.0", [*tags, "v0.4.0-beta.1", "v0.4.0-rc.1"]), "v0.4.0")
        self.assertEqual(next_tag("0.4.1-alpha.1", ["v0.4.0"]), "v0.4.1-alpha.1")

    def test_reject_malformed_versions(self):
        for version in ("0.4", "01.2.3", "0.4.0-dev.1", "0.4.0-alpha.0", "0.4.0-alpha.01", "0.4.0-rc.0"):
            with self.subTest(version=version), self.assertRaises(ValueError):
                next_tag(version, [])

    def test_reject_downgrade(self):
        cases = [
            ("0.4.0-alpha.2", ["v0.4.0-alpha.3"]),
            ("0.4.0-alpha.10", ["v0.4.0-beta.1"]),
            ("0.4.0-beta.2", ["v0.4.0-rc.1"]),
            ("0.4.0-rc.1", ["v0.4.0"]),
            ("0.3.9", ["v0.4.0-alpha.1"]),
            ("0.4.0", ["v0.4.1-alpha.1"]),
        ]
        for version, tags in cases:
            with self.subTest(version=version, tags=tags), self.assertRaises(ValueError):
                next_tag(version, tags)

    def test_all_checked_in_versions_match(self):
        version = (ROOT / "version.txt").read_text().strip()
        self.assertFalse([e.display for e in collect_edits(ROOT, version) if e.changed])

    def test_version_patterns_agree(self):
        cliff_pattern = re.compile(tomllib.loads((ROOT / "cliff.toml").read_text())["git"]["tag_pattern"])
        valid = ("0.4.0-alpha.1", "0.4.0-alpha.10", "0.4.0-beta.1", "0.4.0-rc.1", "1.2.3", "0.0.0")
        invalid = ("0.4", "01.2.3", "1.02.3", "1.2.03", "0.4.0-dev.1", "0.4.0-alpha.0", "0.4.0-alpha.01", "0.4.0-rc.0")
        for version in valid:
            with self.subTest(valid=version):
                self.assertIsNotNone(SEMVER.fullmatch(version))
                self.assertIsNotNone(RELEASE.fullmatch("v" + version))
                self.assertIsNotNone(cliff_pattern.fullmatch("v" + version))
        for version in invalid:
            with self.subTest(invalid=version):
                self.assertIsNone(SEMVER.fullmatch(version))
                self.assertIsNone(RELEASE.fullmatch("v" + version))
                self.assertIsNone(cliff_pattern.fullmatch("v" + version))
