from seats.waitlist import Waitlist

HOLD = "reserve"


def event_for(seat):
    return {"event": HOLD, "seat": seat}


def join(names):
    waitlist = Waitlist()
    return [waitlist.reserve(name) for name in names]
