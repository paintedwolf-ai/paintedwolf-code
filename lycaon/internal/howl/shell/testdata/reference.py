"""Record bytes from the pinned reference executable, with startup files disabled."""
import json
import subprocess

version = subprocess.check_output(["sqlite3", "-version"], text=True).strip()
if not version.startswith("3.55.0 2026-12-07 14:18:39 c63252be05c68d554991a6c822b67595ea358916c16f2c27d1c611000e56a985"):
    raise RuntimeError("wrong reference binary: " + version)

cases = []
def record(flags, sql, stdin=False):
    args = ["sqlite3", "-init", "/dev/null", *flags, ":memory:"]
    if not stdin:
        args.append(sql)
    result = subprocess.run(args, input=sql.encode() if stdin else b"", capture_output=True)
    cases.append(dict(flags=flags, sql=sql, stdin=stdin, out=result.stdout.decode(),
                      diagnostic=bool(result.stderr), status=result.returncode))

values = """SELECT 'a,b' AS x, NULL AS y, 'Ω' AS u, '' AS blank
UNION ALL SELECT '"quoted"', ' leading ', 'row;2', '2' ORDER BY x DESC;"""
for flags in ["", "-list", "-header", "-line", "-column", "-column -noheader", "-csv",
              "-csv -header", "-header -csv", "-json", "-batch -bail -header -list",
              "-separator : -nullvalue NA -header", "-header -noheader", "-readonly"]:
    for stdin in [True, False]:
        record(flags.split(), values, stdin)
for flags in ["-json", "-list -header", "-csv -header"]:
    record(flags.split(), "SELECT 1 AS x, NULL AS x, 'x'||char(10)||'y' AS y, 'A&B' AS amp;")
    record(flags.split(), "SELECT 1 WHERE 0; SELECT 'quoted;''ok' AS q; SELECT 2;")
for sql in ["SELECT 1 WHERE 0;", "SELECT * FROM no_such_table;", "SELECT 'unterminated"]:
    record([], sql)
record([], ".mode csv\n.headers on\nSELECT char(97,34,98) AS q, NULL AS n;\n", True)
# Two answers of 3.55.0 are not recorded, because the shell differs on purpose.
# Every script with .parameter ends with status 1, although each statement works
# and nothing is reported. And -header writes the names above a statement that
# fails on its first row.
for flags in ["-json", "-list", "-csv", "-column", "-column -noheader", "-line"]:
    for sql in [
        "SELECT 1.0 AS x, -10.5 AS big, 'A B' AS q, 'a'||char(10)||'b' AS line, '中' AS u, '🔎' AS emoji;",
        "SELECT 1.0 a, 1e-10 b,1e10 c, 0.123456789012345678 d;",
        "SELECT 'a'||char(10)||'b' AS s,'x' AS t UNION ALL SELECT 'hi', '1'||char(10)||'2' ORDER BY 1;",
        "SELECT char(9)||'a'||char(10)||'b' q, 2 n;",
        "SELECT x'004162' b, '1'||char(0)||'z' t;",
        "SELECT 9e999 a, -9e999 b;",
    ]:
        record(flags.split(), sql)
# When the header of an empty result is written, and what a later flag or dot
# command leaves of an earlier one.
empty = "SELECT 1 AS a, 2 AS b WHERE 0;\n"
for flags in ["-header", "-csv -header", "-column", "-header -column", "-noheader -column", "-column -list",
              "-header -line", "-header -json", "-header -csv -noheader"]:
    record(flags.split(), empty)
    record(flags.split(), "SELECT 1 AS a, 2 AS b;")
for flags, script in [
    ("", ".headers on\n"), ("", ".mode column\n"), ("", ".mode column\n.headers on\n"), ("", ".headers off\n.mode column\n"),
    ("", ".headers on\n.mode csv\n"), ("", ".mode csv\n.mode column\n"), ("-header", ".mode csv\n"),
    ("-header", ".headers on\n"), ("-header", ".headers off\n"), ("-column", ".mode list\n"), ("-csv", ".headers on\n"),
    ("-separator :", ".mode csv\n"), ("-nullvalue NA", ".mode csv\n"), ("", ".separator :\n.mode csv\n"),
]:
    record(flags.split(), script + empty + "SELECT NULL AS a, 2 AS b;\n", True)
for flags in ["-separator : -csv", "-csv -separator :", "-nullvalue NA -csv", "-nullvalue NA -list", "-nullvalue NA -json",
              "-nullvalue NA -column", "-nullvalue NA -line", "-separator : -list", "-separator : -column"]:
    record(flags.split(), "SELECT NULL AS a, 2 AS b;")
record(["-header"], "CREATE TEMP TABLE t(a); INSERT INTO t VALUES(1) RETURNING a; UPDATE t SET a=2 WHERE a>9 RETURNING a; DELETE FROM t;")
for flags in ["-column", "-json", "-line"]:
    record(flags.split(), "SELECT abs(-9223372036854775808) AS a;")
for flags in ["-csv", "-csv -header", "-list", "-line", "-json"]:
    record(flags.split(), "SELECT char(1)||'a' AS t, char(27)||'[0m' AS e, char(13)||'x' AS c, char(127) AS d, 3 AS \"k\x01\";")
    record(flags.split(), "SELECT x'01' AS a, x'2c' AS b, x'20' AS c, x'22' AS d, x'' AS e, x'c3a9' AS f, x'0a41' AS g;")
print(json.dumps(dict(version=version, cases=cases), ensure_ascii=False, indent=2))
