#!/usr/bin/env python3
"""Compare security scanner output with a checked-in baseline.

Only findings missing from the baseline fail the check, so the nightly job
reports regressions instead of the whole historical backlog.

    check_baseline.py govulncheck govulncheck.json govulncheck-baseline.txt [--update]
    check_baseline.py gosec gosec.json gosec-baseline.txt [--update]
"""
import argparse
import json
import os
import sys


def iter_json_stream(text):
    dec = json.JSONDecoder()
    i = 0
    while True:
        while i < len(text) and text[i].isspace():
            i += 1
        if i >= len(text):
            return
        obj, i = dec.raw_decode(text, i)
        yield obj


def govulncheck_findings(path):
    """Vulnerabilities whose vulnerable symbol is reachable from our code."""
    found = {}
    with open(path) as f:
        for obj in iter_json_stream(f.read()):
            finding = obj.get("finding")
            if not finding or not finding.get("trace"):
                continue
            frame = finding["trace"][0]
            if not frame.get("function"):
                continue  # module/package-level only, not called
            osv = finding["osv"]
            desc = "%s@%s (fixed in %s)" % (
                frame.get("module", "?"), frame.get("version", "?"),
                finding.get("fixed_version") or "none")
            found.setdefault(osv, desc)
    return found


def gosec_findings(path, root):
    """Fingerprint = rule + file + source line text, so line shifts do not matter."""
    with open(path) as f:
        data = json.load(f)
    found = {}
    for issue in data.get("Issues") or []:
        fpath = os.path.realpath(issue["file"])
        if not fpath.startswith(root + os.sep):
            continue  # cgo-generated files in the build cache
        rel = os.path.relpath(fpath, root)
        line = str(issue["line"]).split("-")[0]
        text = ""
        for code_line in issue.get("code", "").splitlines():
            num, _, rest = code_line.partition(":")
            if num.strip() == line:
                text = " ".join(rest.split())
                break
        key = "%s %s %s" % (issue["rule_id"], rel, text)
        found.setdefault(key, "%s:%s %s" % (rel, issue["line"], issue["details"]))
    return found


def load_baseline(path):
    if not os.path.exists(path):
        return set()
    with open(path) as f:
        # "  # ..." is a trailing note; keys never contain two spaces (whitespace is collapsed).
        return {l.rstrip("\n").split("  #")[0] for l in f if l.strip() and not l.startswith("#")}


def summary(lines):
    out = os.environ.get("GITHUB_STEP_SUMMARY")
    if out:
        with open(out, "a") as f:
            f.write("\n".join(lines) + "\n")


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("tool", choices=["govulncheck", "gosec"])
    ap.add_argument("report")
    ap.add_argument("baseline")
    ap.add_argument("--root", default=os.getcwd())
    ap.add_argument("--update", action="store_true", help="rewrite baseline with current findings")
    args = ap.parse_args()

    if args.tool == "govulncheck":
        found = govulncheck_findings(args.report)
    else:
        found = gosec_findings(args.report, os.path.realpath(args.root))

    if args.update:
        with open(args.baseline, "w") as f:
            f.write("# Known %s findings; regenerate with check_baseline.py --update.\n" % args.tool)
            f.write("# Remove entries once fixed; new findings fail the security workflow.\n")
            for k in sorted(found):
                f.write("%s  # %s\n" % (k, found[k]) if args.tool == "govulncheck" else k + "\n")
        print("wrote %d entries to %s" % (len(found), args.baseline))
        return 0

    baseline = load_baseline(args.baseline)
    new = sorted(set(found) - baseline)
    fixed = sorted(baseline - set(found))
    lines = ["### %s: %d findings, %d new, %d no longer reported" % (
        args.tool, len(found), len(new), len(fixed))]
    for k in new:
        lines.append("- NEW `%s` %s" % (k, found[k]))
    for k in fixed:
        lines.append("- fixed (remove from baseline) `%s`" % k)
    print("\n".join(lines))
    summary(lines)
    return 1 if new else 0


if __name__ == "__main__":
    sys.exit(main())
