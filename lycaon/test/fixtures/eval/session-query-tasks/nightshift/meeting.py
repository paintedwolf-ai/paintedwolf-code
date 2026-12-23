class Slot:
    def __init__(self, start):
        self.start = start

    def time(self):
        return self.start


def opens(time):
    return time.time()


def first(starts):
    return min(opens(Slot(start)) for start in starts)
