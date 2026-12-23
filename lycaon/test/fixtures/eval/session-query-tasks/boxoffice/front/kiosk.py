import seats.holds


def tap(seat, name):
    return "kiosk: " + seats.holds.reserve(seat, name)
