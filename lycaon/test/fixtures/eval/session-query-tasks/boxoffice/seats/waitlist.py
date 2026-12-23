class Waitlist:
    def __init__(self):
        self.names = []

    def reserve(self, name):
        self.names.append(name)
        return len(self.names)
