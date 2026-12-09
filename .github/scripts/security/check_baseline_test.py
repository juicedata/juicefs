#!/usr/bin/env python3
"""Unit tests for check_baseline.py.

Run: python3 -m unittest discover -s .github/scripts/security -p '*_test.py'
"""
import json
import os
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import check_baseline  # noqa: E402


class CheckBaselineTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.root = os.path.realpath(self.tmp.name)
        os.environ.pop("GITHUB_STEP_SUMMARY", None)

    def tearDown(self):
        self.tmp.cleanup()

    def write(self, name, content):
        path = os.path.join(self.root, name)
        with open(path, "w") as f:
            f.write(content if isinstance(content, str) else json.dumps(content))
        return path

    def gosec(self, report, baseline=""):
        return check_baseline.main([
            "gosec", self.write("gosec.json", report), self.write("baseline.txt", baseline), "--root", self.root])

    def issue(self, rule="G304", fname="a.go", line="10"):
        return {"rule_id": rule, "file": os.path.join(self.root, fname), "line": line, "details": "d"}

    def test_gosec_clean_report(self):
        report = {"Golang errors": {}, "Issues": [], "Stats": {"files": 3}}
        self.assertEqual(self.gosec(report), 0)

    def test_gosec_new_finding_fails(self):
        report = {"Golang errors": {}, "Issues": [self.issue()], "Stats": {"files": 3}}
        self.assertEqual(self.gosec(report), 1)
        self.assertEqual(self.gosec(report, "G304 a.go 1\n"), 0)

    def test_gosec_count_increase_fails(self):
        report = {"Golang errors": {}, "Issues": [self.issue(line="1"), self.issue(line="2")], "Stats": {"files": 1}}
        self.assertEqual(self.gosec(report, "G304 a.go 1\n"), 1)

    def test_gosec_load_errors_fail(self):
        report = {"Golang errors": {"/x/b.go": [{"line": 1, "error": "undefined: foo"}]},
                  "Issues": [], "Stats": {"files": 3}}
        self.assertEqual(self.gosec(report), 2)

    def test_gosec_truncated_report_fails(self):
        self.assertEqual(self.gosec('{"Issues": ['), 2)
        self.assertEqual(self.gosec({"Issues": []}), 2)
        self.assertEqual(self.gosec({"Issues": [], "Stats": {"files": 0}}), 2)

    def govulncheck(self, objs, baseline=""):
        text = "\n".join(json.dumps(o) for o in objs) if isinstance(objs, list) else objs
        return check_baseline.main([
            "govulncheck", self.write("vuln.json", text), self.write("baseline.txt", baseline)])

    def finding(self, osv="GO-2024-0001"):
        return {"finding": {"osv": osv, "trace": [{"module": "m", "version": "v1", "function": "F"}]}}

    def test_govulncheck(self):
        cfg = {"config": {"protocol_version": "v1.0.0"}}
        self.assertEqual(self.govulncheck([cfg]), 0)
        self.assertEqual(self.govulncheck([cfg, self.finding()]), 1)
        self.assertEqual(self.govulncheck([cfg, self.finding()], "GO-2024-0001  # note\n"), 0)

    def test_govulncheck_invalid_report_fails(self):
        self.assertEqual(self.govulncheck(""), 2)
        self.assertEqual(self.govulncheck([self.finding()]), 2)
        self.assertEqual(self.govulncheck('{"config": {}}\n{"finding": '), 2)


if __name__ == "__main__":
    unittest.main()
