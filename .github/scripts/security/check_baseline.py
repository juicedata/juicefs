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


class ReportError(Exception):
    """The scanner report is missing, truncated, or the scan did not cover the code."""


def govulncheck_findings(path):
    """Vulnerabilities whose vulnerable symbol is reachable from our code."""
    found = {}
    with open(path) as f:
        text = f.read()
    try:
        objs = list(iter_json_stream(text))
    except ValueError as e:
        raise ReportError("govulncheck report is not a valid JSON stream: %s" % e)
    # A complete run always starts with a config message; an empty or truncated
    # report would otherwise look like "no findings".
    if not any("config" in obj for obj in objs if isinstance(obj, dict)):
        raise ReportError("govulncheck report has no config message (empty or truncated report)")
    for obj in objs:
        finding = obj.get("finding") if isinstance(obj, dict) else None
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


def load_gosec_report(path):
    """Load a gosec JSON report and reject reports that did not scan the code.

    gosec runs with -no-fail and still writes a report when packages fail to
    load or type-check; those packages are silently skipped. Treat such a
    report as a failure instead of "no new findings".
    """
    try:
        with open(path) as f:
            data = json.load(f)
    except ValueError as e:
        raise ReportError("gosec report is not valid JSON: %s" % e)
    if not isinstance(data, dict) or "Issues" not in data or "Stats" not in data:
        raise ReportError("gosec report is missing Issues/Stats (truncated or wrong format)")
    errors = data.get("Golang errors") or {}
    if errors:
        details = []
        for fpath, errs in sorted(errors.items()):
            for e in errs or []:
                details.append("%s:%s: %s" % (fpath, e.get("line", "?"), e.get("error", e)))
        raise ReportError("gosec could not load %d file(s), they were not scanned:\n  %s" % (
            len(errors), "\n  ".join(details[:20])))
    stats = data.get("Stats") or {}
    if not stats.get("files"):
        raise ReportError("gosec scanned 0 files")
    return data


def gosec_findings(path, root):
    """Group findings by (rule_id, file) so refactoring a baselined line does not break CI."""
    data = load_gosec_report(path)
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


def warn_stale(tool, baseline, items):
    """Annotate baseline entries that are no longer reported so they get removed."""
    if items and os.environ.get("GITHUB_ACTIONS"):
        print("::warning file=%s::%s baseline has %d stale entr%s; run check_baseline.py --update "
              "and commit the result to keep the baseline tight" % (
                  baseline, tool, len(items), "y" if len(items) == 1 else "ies"))


def main(argv=None):
    ap = argparse.ArgumentParser()
    ap.add_argument("tool", choices=["govulncheck", "gosec"])
    ap.add_argument("report")
    ap.add_argument("baseline")
    ap.add_argument("--root", default=os.getcwd())
    ap.add_argument("--update", action="store_true", help="rewrite baseline with current findings")
    args = ap.parse_args(argv)
    try:
        return run(args)
    except ReportError as e:
        lines = ["### %s: invalid report" % args.tool, "- %s" % e]
        print("\n".join(lines), file=sys.stderr)
        summary(lines)
        return 2


def run(args):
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
        warn_stale("govulncheck", args.baseline, fixed)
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
    warn_stale("gosec", args.baseline, fixed_items)
    return 1 if new_items else 0


if __name__ == "__main__":
    sys.exit(main())
