import json
import unittest
from pathlib import Path

from alpha_tag import next_tag
from bump_version import collect_edits, plan_package_lock


ROOT = Path(__file__).resolve().parents[1]


class AlphaRelease(unittest.TestCase):
    def test_first_tag(self):
        self.assertEqual(next_tag("0.4.0-alpha.1", []), "v0.4.0-alpha.1")
        self.assertEqual(next_tag("0.4.0-alpha.2", []), "v0.4.0-alpha.2")

    def test_existing_tag_is_skipped(self):
        self.assertIsNone(next_tag("0.4.0-alpha.1", ["v0.4.0-alpha.1"]))
        self.assertIsNone(next_tag("0.4.0-alpha.2", ["v0.4.0-alpha.1", "v0.4.0-alpha.2"]))

    def test_new_higher_alpha_tag(self):
        tags = ["v0.4.0-alpha.9", "v0.4.0-alpha.10", "v0.3.0", "v-backup"]
        self.assertEqual(next_tag("0.4.0-alpha.11", tags), "v0.4.0-alpha.11")

    def test_reject_other_channels_and_malformed_counters(self):
        for version in ("0.4.0", "0.4.0-beta.1", "0.4.0-rc.1", "0.4.0-alpha.0", "0.4.0-alpha.01"):
            with self.subTest(version=version), self.assertRaises(ValueError):
                next_tag(version, [])

    def test_reject_downgrade_and_graduated_series(self):
        with self.assertRaises(ValueError):
            next_tag("0.4.0-alpha.2", ["v0.4.0-alpha.3"])
        for tag in ("v0.4.0", "v0.4.0-beta.1", "v0.4.0-rc.1"):
            with self.subTest(tag=tag), self.assertRaises(ValueError):
                next_tag("0.4.0-alpha.2", [tag])

    def test_all_checked_in_versions_match(self):
        version = (ROOT / "version.txt").read_text().strip()
        self.assertFalse([e.display for e in collect_edits(ROOT, version) if e.changed])

    def test_lockfile_dependencies_unchanged_by_bump(self):
        edit = plan_package_lock(ROOT, "1.2.3-alpha.5")
        expected = json.loads(edit.old_text)
        expected["version"] = expected["packages"][""]["version"] = "1.2.3-alpha.5"
        self.assertEqual(json.loads(edit.new_text), expected)
