#!/usr/bin/env python3
"""Evaluate an immutable router image or one local OCI build, without running it."""

import argparse
import base64
from datetime import datetime, timedelta, timezone
import hashlib
import json
from pathlib import Path
import re
import subprocess
import sys

POLICY = Path(__file__).with_name("scanner.json")
DIGEST = r"sha256:[0-9a-f]{64}"
PLATFORMS = ("amd64", "arm64")


def require(ok, message):
    if not ok:
        raise ValueError(message)


def timestamp(value):
    parsed = datetime.fromisoformat(value.replace("Z", "+00:00"))
    require(parsed.tzinfo is not None, "timestamp requires a timezone")
    return parsed.astimezone(timezone.utc)


def evaluate(report, policy, commit, arch, reference, now):
    descriptor = report["descriptor"]
    scanner = policy["image"]
    require(descriptor["name"] == "grype" and
            scanner.split("@")[0] == "anchore/grype:v" + descriptor["version"], "unexpected scanner")
    db = descriptor["db"]["status"]
    age = now - timestamp(db["built"])
    require(db["valid"] is True and -timedelta(minutes=5) <= age <= timedelta(hours=72),
            "invalid or stale vulnerability database")
    target = report["source"]["target"]
    digest = "sha256:" + hashlib.sha256(base64.b64decode(target["manifest"], validate=True)).hexdigest()
    require(target["manifestDigest"] == digest, "inconsistent manifest digest")
    require(target["architecture"] == arch and target["os"] == "linux", "unexpected platform")
    require(target["labels"]["org.opencontainers.image.revision"] == commit, "wrong source commit")
    require(report["distro"]["name"] == "debian", "missing Debian inventory")
    require(isinstance(report["matches"], list), "missing match list")
    exceptions = set()
    for item in policy["exceptions"]:
        require(item["owner"].strip() and item["reason"].strip(), "incomplete exception")
        start, end = timestamp(item["issued"]), timestamp(item["expires"])
        require(start <= now < end <= start + timedelta(days=30), "invalid or expired exception")
        require(re.fullmatch(DIGEST, item["digest"]), "exception requires a manifest digest")
        exceptions.add((item["digest"], item["id"], item["package"], item["version"]))

    blocked, review, waived = [], [], []
    for match in report["matches"]:
        vuln, package = match["vulnerability"], match["artifact"]
        if vuln["severity"].lower() not in ("high", "critical"):
            continue
        key = (digest, vuln["id"], package["name"], package["version"])
        if key in exceptions:
            waived.append(key)
        elif vuln["fix"]["state"] in ("not-fixed", "wont-fix"):
            review.append(key)
        else:
            blocked.append(key)
    return dict(commit=commit, platform="linux/" + arch, reference=reference, digest=digest,
                scanner=scanner, database_built=db["built"], scanned_at=now.isoformat(),
                blocked=blocked, needs_review=review, waived=waived)


def scan(args, policy):
    image = policy["image"]
    require(re.fullmatch(r"anchore/grype:v[0-9.]+@" + DIGEST, image), "pin the scanner by digest")
    cmd = ["docker", "run", "--rm", "--cap-drop=ALL", "--security-opt=no-new-privileges",
           "-e", "GRYPE_CHECK_FOR_APP_UPDATE=false", "-e", "GRYPE_DB_MAX_ALLOWED_BUILT_AGE=72h"]
    if args.archive:
        source = "oci-archive:/image.tar"
        cmd += ["--mount", f"type=bind,src={args.archive.resolve(strict=True)},dst=/image.tar,readonly"]
    else:
        require(re.fullmatch(r"[a-z0-9./:_-]+@" + DIGEST, args.image), "expected a registry digest")
        source = "registry:" + args.image
        if args.auth:
            cmd += ["--mount", f"type=bind,src={args.auth.resolve(strict=True)},dst=/auth/config.json,readonly",
                    "-e", "DOCKER_CONFIG=/auth"]
    result = subprocess.run(cmd + [image, source, "--platform", "linux/" + args.arch, "-o", "json"],
                            stdout=subprocess.PIPE, check=True, timeout=600)
    return json.loads(result.stdout)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    source = parser.add_mutually_exclusive_group(required=True)
    source.add_argument("--archive", type=Path)
    source.add_argument("--image")
    parser.add_argument("--commit", required=True)
    parser.add_argument("--arch", choices=PLATFORMS, required=True)
    parser.add_argument("--auth", type=Path, help="dedicated read-only registry config.json")
    parser.add_argument("--out", type=Path, default=Path("image-reports"))
    args = parser.parse_args()
    args.out.mkdir(parents=True, exist_ok=True)
    result = args.out / (args.arch + ".json")
    result.unlink(missing_ok=True)
    try:
        require(re.fullmatch(r"[0-9a-f]{40}", args.commit), "expected full source SHA")
        policy = json.loads(POLICY.read_text())
        report = scan(args, policy)
        decision = evaluate(report, policy, args.commit, args.arch, args.image, datetime.now(timezone.utc))
        # Never retain registry configuration, environment or raw image config.
        result.write_text(json.dumps({"decision": decision, "matches": report["matches"],
                                      "exceptions": policy["exceptions"]}, indent=2))
        print(args.arch, decision["digest"], len(decision["blocked"]), "blocked,",
              len(decision["needs_review"]), "require review,", len(decision["waived"]), "waived")
        return int(bool(decision["blocked"]))
    except (OSError, ValueError, KeyError, TypeError, AttributeError, subprocess.SubprocessError) as err:
        result.write_text(json.dumps({"status": "error", "commit": args.commit, "platform": args.arch}))
        print("Image scan failed:", err, file=sys.stderr)
        return 2


if __name__ == "__main__":
    sys.exit(main())
