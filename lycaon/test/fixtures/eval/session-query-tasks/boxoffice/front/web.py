from seats import reserve


def order(seat, name):
    return "web: " + reserve(seat, name)
