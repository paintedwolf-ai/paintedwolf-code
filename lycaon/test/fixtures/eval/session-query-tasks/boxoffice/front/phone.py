from seats.holds import reserve as hold


def call_in(seat, name):
    return "phone: " + hold(seat, name)
