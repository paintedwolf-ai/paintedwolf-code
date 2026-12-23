from parking.holds import reserve


def park(bay, plate):
    return "garage: " + reserve(bay, plate)
