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
    """Group findings by (rule_id, file) so refactoring a baselined line does not break CI."""
    with open(path) as f:
        data = json.load(f)
    found = {}
    for issue in data.get("Issues") or []:
        fpath = os.path.realpath(issue["file"])
        if not fpath.startswith(root + os.sep):
            continue  # cgo-generated files in the build cache
        rel = os.path.relpath(fpath, root).replace(os.sep, "/")
        key = "%s %s" % (issue["rule_id"], rel)
        line_str = str(issue.get("line", ""))
        try:
            line_num = int(line_str.split("-")[0])
        except ValueError:
            line_num = 0
        found.setdefault(key, []).append((line_num, line_str, issue.get("details", "")))
    for k in found:
        found[k].sort(key=lambda item: (item[0], item[1], item[2]))
    return found


def load_baseline(path):
    if not os.path.exists(path):
        return set()
    with open(path) as f:
        # "  # ..." is a trailing note; keys never contain two spaces (whitespace is collapsed).
        return {l.rstrip("\n").split("  #")[0] for l in f if l.strip() and not l.startswith("#")}


def load_gosec_baseline(path):
    counts = {}
    if not os.path.exists(path):
        return counts
    with open(path) as f:
        for raw in f:
            line = raw.rstrip("\n").split("  #")[0].strip()
            if not line or line.startswith("#"):
                continue
            parts = line.split()
            if len(parts) < 2:
                continue
            key = "%s %s" % (parts[0], parts[1])
            if len(parts) == 3 and parts[2].isdigit():
                counts[key] = counts.get(key, 0) + int(parts[2])
            else:
                # Backwards compatibility with legacy "<rule> <file> <source line>" entries.
                counts[key] = counts.get(key, 0) + 1
    return counts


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
        if args.update:
            with open(args.baseline, "w") as f:
                f.write("# Known govulncheck findings; regenerate with check_baseline.py --update.\n")
                f.write("# Remove entries once fixed; new findings fail the security workflow.\n")
                for k in sorted(found):
                    f.write("%s  # %s\n" % (k, found[k]))
            print("wrote %d entries to %s" % (len(found), args.baseline))
            return 0

        baseline = load_baseline(args.baseline)
        new = sorted(set(found) - baseline)
        fixed = sorted(baseline - set(found))
        lines = ["### govulncheck: %d findings, %d new, %d no longer reported" % (
            len(found), len(new), len(fixed))]
        for k in new:
            lines.append("- NEW `%s` %s" % (k, found[k]))
        for k in fixed:
            lines.append("- fixed (remove from baseline) `%s`" % k)
        print("\n".join(lines))
        summary(lines)
        return 1 if new else 0

    found = gosec_findings(args.report, os.path.realpath(args.root))
    if args.update:
        with open(args.baseline, "w") as f:
            f.write("# Known gosec findings (rule, file, count); regenerate with check_baseline.py --update.\n")
            f.write("# Update or remove entries once fixed; new or increased findings fail the security workflow.\n")
            for k in sorted(found):
                f.write("%s %d\n" % (k, len(found[k])))
        print("wrote %d entries (%d findings) to %s" % (
            len(found), sum(len(v) for v in found.values()), args.baseline))
        return 0

    baseline = load_gosec_baseline(args.baseline)
    total_found = sum(len(v) for v in found.values())
    new_items = []
    fixed_items = []
    new_count = 0
    fixed_count = 0
    for k in sorted(set(found) | set(baseline)):
        cur_list = found.get(k, [])
        cur = len(cur_list)
        base = baseline.get(k, 0)
        if cur > base:
            new_count += cur - base
            locs = ", ".join("%s:%s" % (k.split(" ", 1)[1], item[1]) for item in cur_list)
            details = "; ".join(dict.fromkeys(item[2] for item in cur_list if item[2]))
            new_items.append("- NEW `%s` (baseline %d, found %d) %s %s" % (k, base, cur, locs, details))
        elif cur < base:
            fixed_count += base - cur
            if cur == 0:
                fixed_items.append("- fixed (remove from baseline) `%s`" % k)
            else:
                fixed_items.append("- fixed (reduce baseline %d -> %d) `%s`" % (base, cur, k))

    lines = ["### gosec: %d findings, %d new, %d no longer reported" % (
        total_found, new_count, fixed_count)]
    lines.extend(new_items)
    lines.extend(fixed_items)
    print("\n".join(lines))
    summary(lines)
    return 1 if new_items else 0


if __name__ == "__main__":
    sys.exit(main())
