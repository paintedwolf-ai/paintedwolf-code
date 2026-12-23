import csv
import sqlite3
from contextlib import closing
from pathlib import Path

if __name__ == "__main__":
    Path("helpline.db").unlink(missing_ok=True)
    with open("calls.csv", newline="") as log, closing(sqlite3.connect("helpline.db")) as db, db:
        db.execute("CREATE TABLE calls(customer TEXT, queue TEXT, started_on TEXT, minutes INTEGER)")
        db.executemany("INSERT INTO calls VALUES (:customer, :queue, :started_on, :minutes)", csv.DictReader(log))
