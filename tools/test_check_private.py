"""Tests of check_private: python3 -m unittest discover -s tools -p 'test_*.py'"""
import re
import unittest

import check_private as cp

DENY = [re.compile("Алиса", re.I)]
ALLOWED = {"alice@example.com"}


def findings(text: str, trailers: set[str] | None = ALLOWED) -> list[str]:
    return cp.scan("коммит 0", text.encode(), DENY, trailers)


class TrailerTest(unittest.TestCase):
    def test_noreply_trailer_passes(self):
        self.assertEqual(findings("Fix it\n\nCo-authored-by: Алиса <1+alice@users.noreply.github.com>\n"), [])

    def test_allowed_address_passes(self):
        self.assertEqual(findings("co-authored-by: Алиса <Alice@Example.com>"), [])

    def test_other_address_is_found(self):
        self.assertEqual(len(findings("Co-authored-by: Алиса <alice@example.org>")), 1)

    def test_name_elsewhere_is_found(self):
        self.assertEqual(len(findings("Ask Алиса\nCo-authored-by: Боб <2+bob@users.noreply.github.com>")), 1)
        self.assertEqual(len(findings("Thanks Алиса. Co-authored-by: X <1+x@users.noreply.github.com>")), 1)

    def test_files_get_no_trailer_rule(self):
        self.assertEqual(len(findings("Co-authored-by: Алиса <1+alice@users.noreply.github.com>", None)), 1)

    def test_secrets_still_found_in_trailer(self):
        key = "AKIA" + "ABCDEFGHIJKLMNOP"  # split: this file must pass the check itself
        line = f"Co-authored-by: {key} <1+x@users.noreply.github.com>"
        self.assertTrue(any("секрет" in f for f in findings(line)))


if __name__ == "__main__":
    unittest.main()
