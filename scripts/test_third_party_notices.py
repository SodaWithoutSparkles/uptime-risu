from contextlib import redirect_stdout
from io import StringIO
from pathlib import Path
from tempfile import TemporaryDirectory
import unittest

from third_party_notices import module_notices


ROOT = Path(__file__).resolve().parents[1]


class ThirdPartyNotices(unittest.TestCase):
    def test_both_panel_builds_ship_the_same_notices(self):
        embedded = (ROOT / "panel/public/THIRD_PARTY_NOTICES.txt").read_text()
        self.assertEqual(embedded, (ROOT / "new_panel/risu/public/THIRD_PARTY_NOTICES.txt").read_text())
        self.assertIn("Meta Platforms", embedded)
        self.assertIn("Vite contributors", embedded)

    def test_include_supplemental_notices_and_require_license(self):
        with TemporaryDirectory() as tmp:
            directory = Path(tmp)
            (directory / "NOTICE").write_text("attribution")
            with self.assertRaisesRegex(SystemExit, "Missing license"):
                module_notices("sample", directory)
            (directory / "LICENSE").write_text("terms")
            (directory / "LICENSE-3RD-PARTY.md").write_text("upstream")
            output = StringIO()
            with redirect_stdout(output):
                module_notices("sample", directory)
            for text in ("attribution", "terms", "upstream"):
                self.assertIn(text, output.getvalue())
