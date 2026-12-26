import json
import unittest
from pathlib import Path

from alpha_tag import next_tag
from bump_version import collect_edits, plan_package_lock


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

    def test_lockfile_dependencies_unchanged_by_bump(self):
        edit = plan_package_lock(ROOT, "1.2.3-alpha.5")
        expected = json.loads(edit.old_text)
        expected["version"] = expected["packages"][""]["version"] = "1.2.3-alpha.5"
        self.assertEqual(json.loads(edit.new_text), expected)
