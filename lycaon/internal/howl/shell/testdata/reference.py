"""Record bytes from the pinned reference executable, with startup files disabled."""
import json
import subprocess

version = subprocess.check_output(["sqlite3", "-version"], text=True).strip()
if not version.startswith("3.54.0 2026-04-09 12:25:13 8fa8248e303219400c646a885e36dfc52eae33d83f4412e3f369b2be5373aapl"):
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
record([], ".parameter init\n.parameter set :x 'foo'\nSELECT :x;\n", True)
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
print(json.dumps(dict(version=version, cases=cases), ensure_ascii=False, indent=2))
