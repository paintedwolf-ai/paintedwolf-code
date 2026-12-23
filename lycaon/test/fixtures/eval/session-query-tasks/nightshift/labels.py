# time.time() is not used here; the caller passes the hour in.
HELP = "Jobs used to read time.time() themselves."


def shift(hour):
    return "late" if hour >= 22 else "early"
