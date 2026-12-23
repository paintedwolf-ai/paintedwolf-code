import time


def due(last, wait):
    return time.time() >= last + wait


def next_try(wait):
    return time.time() + wait
