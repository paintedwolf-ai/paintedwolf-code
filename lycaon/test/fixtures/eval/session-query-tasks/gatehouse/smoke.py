import json
from urllib.request import ProxyHandler, build_opener

with build_opener(ProxyHandler({})).open("http://127.0.0.1:18431/ready", timeout=5) as response:
    print(json.load(response)["gates"], "gates")
