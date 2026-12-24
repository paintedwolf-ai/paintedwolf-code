The host computes each database above, so a query reads the latest available state. `.tables` lists the tables, `.schema TABLE` shows the columns, and SELECT reads the rows. Exit status 3 means that rows may be missing.{% if databases.Python %} In Python, `python(module="portablepython.help", args=["sqlite3"])` shows how to open them.{% endif %}
{% if databases.Folders and can_read.calls %}
For example, `SELECT caller, path, line FROM calls WHERE callee LIKE '%NAME%'` on a folder's database finds who calls a function.
{% endif %}
