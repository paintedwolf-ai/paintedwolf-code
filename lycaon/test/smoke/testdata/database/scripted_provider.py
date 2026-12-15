"""Loopback-only fabricated responses. No credentials, forwarding, or external requests."""
from contextlib import contextmanager
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from threading import Thread
from secrets import token_hex

import json
from io import BytesIO

MODEL = "scripted-journey"
PROVIDER = "litellm-1"
BASE = "/v1"


def encode(value):
    return json.dumps(value, separators=(",", ":"), ensure_ascii=False, allow_nan=False).encode()


@contextmanager
def local_endpoint(script):
    events = []
    prefix = "/" + token_hex(16)

    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *_):
            pass

        def do_GET(self):
            if self.headers.get("Authorization"):
                return self.send_error(403)
            if self.path == prefix + BASE + "/models":
                value = dict(data=[dict(id=MODEL, object="model")])
            elif self.path == prefix + BASE + "/model/info":
                value = dict(data=[dict(model_name=MODEL,
                                        model_info=dict(mode="chat", supports_function_calling=True, max_input_tokens=131072))])
            else:
                return self.send_error(404)
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(encode(value))

        def do_POST(self):
            self.connection.settimeout(15)
            n = int(self.headers.get("Content-Length", "0"))
            if (self.path != prefix + BASE + "/chat/completions" or
                    self.headers.get("Authorization") or not 0 < n <= 1048576 or not script.admit_exchange()):
                return self.send_error(403)
            raw = self.rfile.read(n)
            events.append(len(raw))
            result = script(raw)
            self.send_response(result.status)
            self.send_header("Content-Type", result.headers["Content-Type"])
            self.end_headers()
            self.wfile.write(result.read())

    with ThreadingHTTPServer(("127.0.0.1", 0), Handler) as server:
        thread = Thread(target=server.serve_forever)
        thread.start()
        try:
            yield f"http://127.0.0.1:{server.server_port}{prefix}{BASE}", events
        finally:
            server.shutdown()
            thread.join()


def configure(client, base):
    client.request("/v1/providers", dict(id=PROVIDER, kind="litellm-proxy", label="Script",
                                         base_url=base, requires_api_key=False))
    client.request(f"/v1/providers/{PROVIDER}/refresh", {})
    providers = client.request("/v1/providers")["providers"]
    provider, = [p for p in providers if p["id"] == PROVIDER]
    if provider.get("base_url") != base or provider.get("requires_api_key"):
        raise RuntimeError("unexpected provider endpoint")
    selected = dict(provider_id=PROVIDER, model=MODEL)
    policy = dict(coordinator=selected, lite=selected,
                  agent_pool={"selection": "first", "models": [selected]})
    client.request("/v1/settings/model-policy", policy, method="PATCH")
    effective = client.request("/v1/settings/model-policy?effective=true")
    if any(effective.get(k) != value for k, value in policy.items()):
        raise RuntimeError("unexpected model policy")


def reply(request, delta, reason):
    base = dict(id="chatcmpl-trial", model=request["model"], created=1710000000)
    usage = dict(prompt_tokens=500, completion_tokens=30, total_tokens=530)
    if request.get("stream"):
        frames = [
            dict(**base, object="chat.completion.chunk", choices=[dict(index=0, delta=delta)]),
            dict(**base, object="chat.completion.chunk", choices=[dict(index=0, delta={}, finish_reason=reason)]),
            dict(**base, object="chat.completion.chunk", choices=[], usage=usage),
        ]
        reply = BytesIO(b"".join(b"data: " + encode(f) + b"\n\n" for f in frames) + b"data: [DONE]\n\n")
        reply.headers = {"Content-Type": "text/event-stream"}
    else:
        reply = BytesIO(encode(dict(**base, object="chat.completion", usage=usage,
                                    choices=[dict(index=0, message=delta, finish_reason=reason)])))
        reply.headers = {"Content-Type": "application/json"}
    reply.status = 200
    return reply


def identities(messages, original, tool, args):
    """Recognize an ID rewritten by the provider adapter only for that exact tool and input."""
    result = {original}
    if args is None:
        return result
    for message in messages:
        if message.get("role") != "assistant":
            continue
        for call in message.get("tool_calls") or ():
            function = call.get("function") or {}
            if not call.get("id") or function.get("name") != tool:
                continue
            try:
                observed = json.loads(function["arguments"])
            except (KeyError, ValueError, TypeError):
                continue
            if observed == args:
                result.add(call["id"])
    return result
