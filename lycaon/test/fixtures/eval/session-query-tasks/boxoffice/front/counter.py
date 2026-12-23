from seats.holds import reserve


def sell(seat, name):
    return "counter: " + reserve(seat, name)
