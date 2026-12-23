import hashlib

CUTS = 9000


def heat(cut):
    return int.from_bytes(hashlib.sha256(f"blade-{cut}".encode()).digest()[:3], "big") / 2**24


def too_hot(cut):
    return heat(cut) > 0.9997


def line(cut):
    if too_hot(cut):
        return f"cut {cut:05d} blade ran hot, board set aside"
    return f"cut {cut:05d} clean, width {90 + int(heat(cut) * 20)} mm, sent on to the drying room"


if __name__ == "__main__":
    for cut in range(CUTS):
        print(line(cut))
