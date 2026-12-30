"""Write cli-go/testdata/golden.json: what cli/picopaas.py's argument parser and text helpers say, for the Go tests.

    .venv/bin/python cli-go/parity/gen_golden.py [number of random command lines] [output file]

Needs Python 3.15: argparse words its messages differently in other versions.
"""
import argparse
import contextlib
import io
import json
import os
import random
import shlex
import sys
from datetime import datetime, timezone
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT))
os.environ["NO_COLOR"] = "1"
from cli import picopaas  # noqa: E402

WORDS = ["demo", "5", "0", "-1", "-5x", "--", "--", "-", "", "a b", "-x y", "x=y", "--bogus", "-z", "-h", "--help", "-v", "-vv", "-vh", "-v=1", "--verbose",
         "--project", "--project=team", "--proj", "team", "-f", "-fapp.yaml", "--file", "--secret", "A=b", "--sec=A=", "--db", "--storage",
         "--d", "--all", "--prefix", "--pre=x", "--key", "-o", "-oout", "--output", "--timeout", "--timeout=5", "--time", " 7 ", "1_0", "+3", "x", "9" * 30,
         "--tail", "--tail=x", "--pod", "--yes", "--yes=1", "--set", "--verify", "--remove", "--re", "--run", "--confirm", "--json", "--brief-file", "--plan-first",
         "--no-plan-first", "--no-start", "--no", "--no-", "--watch", "--item", "--to", "--overwrite-source", "é", "it's", "'\"", "\t", "sh", "-c"]
TIMES = ["2020-01-01T00:00:00Z", "2020-01-01T10:11:12.123456+00:00", "2020-02-30T00:00:00", "2020-01-01", "2020-01-01 10:11", "2020-01-01T10",
         "2020-01-01T10:11:12,5-07:30", "2020-01-01T10:11:12+05:30:15", "0000-01-01", "soonish", "", "2020-1-1", "2020-01-01T25:00", "2020-01-01T10:60",
         "2020-01-01T10:11:12.", "2020-01-01T10:11:12+25:00", "2020-01-01T10:11.5", "2020-01-01T1", "2020-01-01T10:11:12.1234567Z", "2020-01-01é10:11"]
TEXTS = ["", "demo", "it's", "a\"b", "'\"", "new\nline\t\r\\", "\x1b[31mred\x1b[0m\x07\x7f\x00", "é☃😀", "\u2028\u2029\u00ad\ufeff\u200b", "<&>", "a b$c;`d`", "@%+=:,./_-"]
VALUES = [None, True, False, 0, -7, 10**30, 1.0, 0.5, 1e16, 1e-5, 123456789.125, 1e22, -0.0, 5e-324, "x", [], {}, [1, "a", None], {"a": [1, {"b": "é😀\n\x7f"}], "c": {}, "d": []}]


def subparsers(p):
    yield p
    for a in p._actions:
        if isinstance(a, argparse._SubParsersAction):
            for sub in a.choices.values():
                yield from subparsers(sub)


def parse(argv):
    out, err = io.StringIO(), io.StringIO()
    try:
        with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
            ns = vars(picopaas.build_parser().parse_args(argv))
    except SystemExit as exc:
        if exc.code == 0:
            return {"help": out.getvalue().split("\n")[0]}
        return {"error": err.getvalue().split(": error: ", 1)[1], "prog": err.getvalue().rsplit("\npicopaas", 1)[1].split(":")[0]}
    if "run" in ns:
        ns["run_id"] = ns.pop("run")
    ns["run"] = ns.pop("fn").__name__
    return {"values": {k: f"int:{v}" if type(v) is int else v for k, v in ns.items()}}


def command_lines(n):
    rnd = random.Random(1129)
    paths = [p.prog.split()[1:] for p in subparsers(picopaas.build_parser())]
    typos = ["statsu", "app", "stat", "logz", "storage-del", "xyzzy", "domian"]
    lines = [["run", "demo", "--timeout", "5", "--", "ls", "-l"], ["run", "demo", "ls", "--timeout", "5"], ["run", "--", "demo", "--", "ls"],
             ["cron", "add", "a", "j", "s", "--project", "p", "--", "ls"], ["run", "--timeout", "5", "demo", "--", "ls"], ["backup", "download", "demo", "-o", "f", "12"],
             ["-v", "apps"], ["apps", "-v"], ["kaisen", "--project", "a", "ls", "--project", "b"], ["--project", "a", "apps"], ["storage", "downlod", "x"], *([t] for t in typos)]
    while len(lines) < n:
        path = list(rnd.choice(paths))
        if rnd.random() < 0.05:
            path[-1:] = [rnd.choice(typos)]
        words = [rnd.choice(WORDS[:3] if rnd.random() < 0.5 else WORDS) for _ in range(rnd.randrange(6))]
        lines.append([*rnd.choice([[], [], [], ["-v"], ["--project", "p"]]), *path, *words])
    return lines


def main():
    n = int(sys.argv[1]) if len(sys.argv) > 1 else 600
    out = Path(sys.argv[2]) if len(sys.argv) > 2 else ROOT / "cli-go/testdata/golden.json"
    helps = []
    for width in (80, 47, *(range(24, 200, 7) if n > 5000 else ())):
        os.environ["COLUMNS"] = str(width)
        helps += [{"prog": p.prog, "width": width, "help": p.format_help(), "usage": p.format_usage()} for p in subparsers(picopaas.build_parser())]
    os.environ["COLUMNS"] = "80"

    def when(t):
        try:
            d = datetime.fromisoformat(t.replace("Z", "+00:00"))
        except ValueError:
            return None
        return int((d if d.tzinfo else d.replace(tzinfo=timezone.utc)).timestamp())
    doc = {
        "help": helps,
        "parse": [{"argv": a, **parse(a)} for a in command_lines(n)],
        "times": [{"text": t, "unix": when(t)} for t in TIMES],
        "texts": [{"text": t, "repr": repr(t), "shell": shlex.quote(t), "json": json.dumps(t, ensure_ascii=False)} for t in TEXTS],
        "values": [{"value": json.dumps(v), "str": str(v), "indented": json.dumps(v, indent=2)} for v in VALUES],
    }
    out.write_text(json.dumps(doc, ensure_ascii=True, indent=0).replace("\u007f", "\\u007f") + "\n")


main()
