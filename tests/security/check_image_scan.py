"""Synthetic Grype report and policy contracts. No registry or scanner needed."""

import base64
from datetime import datetime, timezone
import hashlib
from pathlib import Path
import sys
import unittest
from unittest.mock import patch
import tempfile
import json

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / "deploy/release"))
import scan_image as scan


class ImagePolicy(unittest.TestCase):
    def setUp(self):
        self.now = datetime(2026, 12, 1, tzinfo=timezone.utc)
        self.sha = "a" * 40
        self.digest = "sha256:" + hashlib.sha256(b"manifest").hexdigest()
        self.policy = json.loads(scan.POLICY.read_text())
        self.policy["exceptions"] = []
        self.db = {"valid": True, "built": "2026-11-30T12:00:00Z"}
        self.match = {"vulnerability": {"severity": "High", "id": "test", "fix": {"state": "fixed"}},
                      "artifact": {"name": "sample", "version": "1"}}
        self.report = {
            "descriptor": {"name": "grype", "version": self.policy["image"].split(":v")[1].split("@")[0],
                           "db": {"status": self.db}},
            "source": {"target": {"architecture": "amd64", "os": "linux",
                                  "labels": {"org.opencontainers.image.revision": self.sha},
                                  "manifest": base64.b64encode(b"manifest").decode(), "manifestDigest": self.digest}},
            "distro": {"name": "debian"}, "matches": [self.match],
        }

    def check(self):
        return scan.evaluate(self.report, self.policy, self.sha, "amd64", None, self.now)

    def test_findings_stay_visible(self):
        self.assertEqual(len(self.check()["blocked"]), 1)
        self.match["vulnerability"]["severity"] = "Critical"
        for state in ("unknown", "fixed"):
            self.match["vulnerability"]["fix"]["state"] = state
            self.assertEqual(len(self.check()["blocked"]), 1)
        for state in ("not-fixed", "wont-fix"):
            self.match["vulnerability"]["fix"]["state"] = state
            self.assertEqual(len(self.check()["needs_review"]), 1)

    def test_exceptions_are_specific_and_expire(self):
        ex = dict(issued="2026-11-30T12:00:00Z", expires="2026-12-10T12:00:00Z", owner="ops",
                  reason="rollout pending", digest=self.digest, id="test", package="sample", version="1")
        self.policy["exceptions"] = [ex]
        self.assertEqual(len(self.check()["waived"]), 1)
        ex["version"] = "2"
        self.assertEqual(len(self.check()["blocked"]), 1)
        for date in ("2026-11-30T23:00:00Z", "2027-01-30T00:00:00Z"):
            ex["expires"] = date
            with self.assertRaises(ValueError):
                self.check()

    def test_bad_evidence_fails(self):
        target = self.report["source"]["target"]
        for obj, field, value in [(self.db, "valid", False), (self.db, "built", "2026-11-30T12:00:00"), (self.db, "built", "2026-11-20T00:00:00Z"),
                                  (target, "manifestDigest", "sha256:" + "0" * 64),
                                  (target, "architecture", "arm64"), (target, "labels", {}),
                                  (self.report, "matches", None), (self.report["distro"], "name", "")]:
            with self.subTest(field=field), patch.dict(obj, {field: value}), self.assertRaises((ValueError, KeyError)):
                self.check()

    def test_mutable_image_cannot_leave_a_clean_report(self):
        with tempfile.TemporaryDirectory() as d:
            output = Path(d) / "amd64.json"
            output.write_text("{}")
            with patch.object(sys, "argv", ["scan", "--image", "router:latest", "--commit", self.sha,
                                           "--arch", "amd64", "--out", d]), patch.object(scan.subprocess, "run") as run:
                self.assertEqual(scan.main(), 2)
                run.assert_not_called()
            self.assertEqual(json.loads(output.read_text())["status"], "error")


if __name__ == "__main__":
    unittest.main()
