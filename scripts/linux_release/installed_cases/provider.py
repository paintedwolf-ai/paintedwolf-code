"""A bounded local provider fixture using the installed app's ordinary API transport."""
from __future__ import annotations

import copy
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import threading

MODEL = 'installed-qualification'
LIMIT = 2 << 20
GUI_LABEL = 'Installed UI qualification'
GUI_KIND = 'litellm-proxy'
GUI_API_KEY = 'installed-local-fixture-key'


def gui_endpoint(port: int) -> str:
    """The loopback endpoint a GUI-purpose fixture serves on its bound port."""
    if type(port) is not int or not 1024 <= port <= 65535:
        raise ValueError('GUI provider fixture port is outside the unprivileged range')
    return f'http://127.0.0.1:{port}/v1'


def _request_shape(request) -> dict | None:
    if not isinstance(request, dict):
        return None
    messages, tools = request.get('messages'), request.get('tools')
    return {
        'model_matches': request.get('model') == MODEL,
        'stream': bool(request.get('stream', False)),
        'roles': [row.get('role') for row in messages if isinstance(row, dict)][:64]
        if isinstance(messages, list) else None,
        'tools': sorted(row['function']['name'] for row in tools
                        if isinstance(row, dict) and isinstance(row.get('function'), dict)
                        and isinstance(row['function'].get('name'), str))[:64]
        if isinstance(tools, list) else None,
    }


class ProviderFixture:
    def __init__(self, calls: list[dict]):
        if not calls or len(calls) > 16:
            raise ValueError('fixture requires one to sixteen tool calls')
        for call in calls:
            if (set(call) != {'name', 'arguments'} or not isinstance(call['name'], str)
                    or not call['name'] or not isinstance(call['arguments'], dict)):
                raise ValueError('fixture tool call has an invalid typed shape')
        self.calls = copy.deepcopy(calls)
        self.observations = []
        self.discovery_observations = []
        self.errors = []
        # Shape of each refused completion request: its tools, message roles and streaming mode.
        self.refusals = []
        # When set, a request that offers no tools (a utility call such as a session title) is answered
        # and recorded with utility=True instead of refused.
        self.answers_utility = False
        self.lock = threading.Lock()
        self.server = None
        self.thread = None
        self.gui_purpose = False
        self.supports_vision = False

    @classmethod
    def gui(cls, calls: list[dict], *, vision: bool = False):
        fixture = cls(calls)
        fixture.gui_purpose = True
        fixture.supports_vision = bool(vision)
        return fixture

    def completion(self, request: dict) -> dict:
        if not isinstance(request, dict) or request.get('model') != MODEL:
            raise ValueError('fixture received a foreign model request')
        messages, tools = request.get('messages'), request.get('tools', [])
        if not isinstance(messages, list) or not messages or not isinstance(tools, list):
            raise ValueError('fixture requires structured chat messages and tools')
        if any(not isinstance(row, dict) or not isinstance(row.get('role'), str) for row in messages):
            raise ValueError('fixture received malformed chat messages')
        available = {row['function']['name'] for row in tools
                     if isinstance(row, dict) and row.get('type') == 'function'
                     and isinstance(row.get('function'), dict)
                     and isinstance(row['function'].get('name'), str)}
        if not available and self.answers_utility:
            with self.lock:
                if len(self.observations) >= 64:
                    raise ValueError('fixture request bound exceeded')
                self.observations.append({'model': MODEL, 'roles': [row['role'] for row in messages],
                                          'tools': [], 'completed': False, 'utility': True})
            return {'id': 'qualification-utility', 'object': 'chat.completion', 'created': 1, 'model': MODEL,
                    'choices': [{'index': 0, 'message': {'role': 'assistant', 'content': 'Fixture session'},
                                 'finish_reason': 'stop'}],
                    'usage': {'prompt_tokens': 1, 'completion_tokens': 1, 'total_tokens': 2}}
        def _is_trailing_visual_projection(idx: int) -> bool:
            if idx != len(messages) - 1 or idx < 1 or messages[idx]['role'] != 'user':
                return False
            preceding_tool_ids: set[str] = set()
            cursor = idx - 1
            while cursor >= 0 and messages[cursor]['role'] == 'tool':
                tid = messages[cursor].get('tool_call_id')
                if isinstance(tid, str) and tid:
                    preceding_tool_ids.add(tid)
                cursor -= 1
            content = messages[idx].get('content')
            if not preceding_tool_ids or not isinstance(content, list) or len(content) < 2 or len(content) % 2 != 0:
                return False
            for caption_part, image_part in zip(content[0::2], content[1::2]):
                if (
                    not isinstance(caption_part, dict)
                    or caption_part.get('type') != 'text'
                    or not isinstance(caption_part.get('text'), str)
                    or not isinstance(image_part, dict)
                    or image_part.get('type') != 'image_url'
                ):
                    return False
                prefix, separator, payload = caption_part['text'].partition(' ')
                if prefix != '[tool:image]' or not separator:
                    return False
                try:
                    caption = json.loads(payload)
                except ValueError:
                    return False
                if (not isinstance(caption, dict) or not isinstance(caption.get('tool_call_id'), str)
                        or caption['tool_call_id'] not in preceding_tool_ids):
                    return False
            return True

        last_user = max(
            (i for i, row in enumerate(messages) if row['role'] == 'user' and not _is_trailing_visual_projection(i)),
            default=-1,
        )
        turn_messages = messages[last_user + 1:]
        expected_names = [call['name'] for call in self.calls]
        candidate_matches: list[list[str]] = []
        # Require one matching assistant emission whose tool names match self.calls in exact order,
        # followed by corresponding role='tool' results strictly after that assistant message.
        for idx, row in enumerate(turn_messages):
            if row['role'] != 'assistant':
                continue
            emitted = row.get('tool_calls')
            if not isinstance(emitted, list) or len(emitted) != len(self.calls):
                continue
            emitted_pairs: list[tuple[str, str]] = []
            valid_emission = True
            for tc in emitted:
                if not isinstance(tc, dict) or tc.get('type') not in (None, 'function'):
                    valid_emission = False
                    break
                tc_id = tc.get('id')
                fn = tc.get('function')
                if not isinstance(tc_id, str) or not tc_id or not isinstance(fn, dict):
                    valid_emission = False
                    break
                fn_name = fn.get('name')
                if not isinstance(fn_name, str) or not fn_name:
                    valid_emission = False
                    break
                emitted_pairs.append((tc_id, fn_name))
            if not valid_emission or [name for _, name in emitted_pairs] != expected_names:
                continue
            ordered_ids = [tc_id for tc_id, _ in emitted_pairs]
            if len(set(ordered_ids)) != len(self.calls):
                continue
            after_results: list[str] = []
            valid_results = True
            for follow in turn_messages[idx + 1:]:
                if follow['role'] != 'tool':
                    break
                follow_id = follow.get('tool_call_id')
                if not isinstance(follow_id, str) or not follow_id:
                    valid_results = False
                    break
                after_results.append(follow_id)
            if (
                valid_results
                and len(after_results) == len(ordered_ids)
                and len(set(after_results)) == len(ordered_ids)
                and set(after_results) == set(ordered_ids)
            ):
                candidate_matches.append(ordered_ids)
        matched_ids = candidate_matches[0] if len(candidate_matches) == 1 else []
        finished = bool(matched_ids)
        message = {'role': 'assistant', 'content': 'Fixture complete.' if finished else None}
        # The installed GUI also issues text-only utility requests for names. They never settle tool calls.
        text_only = self.gui_purpose and not tools and all(
            row['role'] in {'system', 'developer', 'user'} and not row.get('tool_calls') for row in messages)
        if text_only:
            message['content'] = 'Installed qualification'
        if not finished and not text_only:
            if not all(call['name'] in available for call in self.calls):
                raise ValueError('required fixture tools were not offered by the installed host')
            message['tool_calls'] = [
                {'id': f'qualification-{i}', 'type': 'function', 'function': {
                    'name': call['name'], 'arguments': json.dumps(call['arguments'])}}
                for i, call in enumerate(self.calls)]
        with self.lock:
            if len(self.observations) >= 64:
                raise ValueError('fixture request bound exceeded')
            self.observations.append({'model': MODEL, 'roles': [row['role'] for row in messages],
                                      'tools': sorted(available), 'completed': finished, 'text_only': text_only,
                                      'matched_tool_call_ids': matched_ids,
                                      'matched_tool_names': expected_names if finished else []})
        return {'id': 'qualification-completion', 'object': 'chat.completion', 'created': 1,
                'model': MODEL, 'choices': [{'index': 0, 'message': message,
                'finish_reason': 'tool_calls' if 'tool_calls' in message else 'stop'}],
                'usage': {'prompt_tokens': 1, 'completion_tokens': 1, 'total_tokens': 2}}

    def stream_choices(self, choice):
        delta = choice['message'].copy()
        if 'tool_calls' in delta:
            delta['tool_calls'] = [dict(row, index=i) for i, row in enumerate(delta['tool_calls'])]
        yield {'index': 0, 'delta': delta, 'finish_reason': choice['finish_reason']}

    def __enter__(self):
        fixture = self

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *args):
                pass

            def respond(self, status, value):
                raw = json.dumps(value).encode()
                self.send_response(status)
                self.send_header('Content-Type', 'application/json')
                self.send_header('Content-Length', str(len(raw)))
                self.end_headers()
                self.wfile.write(raw)

            def do_GET(self):
                if fixture.gui_purpose and self.path == '/v1/model/info':
                    if self.headers.get('Authorization') != 'Bearer ' + GUI_API_KEY:
                        return self.respond(401, {'error': 'fixture-credential-required'})
                    with fixture.lock:
                        if len(fixture.discovery_observations) >= 64:
                            return self.respond(429, {'error': 'fixture-discovery-bound'})
                        fixture.discovery_observations.append({'kind': GUI_KIND, 'model': MODEL,
                            'path': '/v1/model/info', 'structured_tools': True, 'fixture_credential_observed': True})
                    return self.respond(200, {'data': [{'model_name': MODEL, 'model_info': {
                        'mode': 'chat', 'max_input_tokens': 131072, 'supports_function_calling': True,
                        'supports_vision': bool(fixture.supports_vision), 'supports_reasoning': False,
                        'supports_response_schema': False, 'supports_prompt_caching': False}}]})
                if self.path != '/v1/models':
                    return self.respond(404, {'error': 'fixture-path-refused'})
                self.respond(200, {'object': 'list', 'data': [
                    {'id': MODEL, 'object': 'model', 'created': 1, 'owned_by': 'qualification'}]})

            def do_POST(self):
                self.connection.settimeout(10)
                request = None
                try:
                    length = int(self.headers.get('Content-Length', '0'))
                    if self.path != '/v1/chat/completions' or not 0 < length <= LIMIT:
                        raise ValueError('fixture request boundary refused')
                    if fixture.gui_purpose and self.headers.get('Authorization') != 'Bearer ' + GUI_API_KEY:
                        return self.respond(401, {'error': 'fixture-credential-required'})
                    raw = self.rfile.read(length)
                    if len(raw) != length:
                        raise ValueError('fixture request was truncated')
                    request = json.loads(raw)
                    completion = fixture.completion(request)
                    if not request.get('stream', False):
                        return self.respond(200, completion)
                    self.send_response(200)
                    self.send_header('Content-Type', 'text/event-stream')
                    self.end_headers()
                    for choice in fixture.stream_choices(completion['choices'][0]):
                        chunk = {**completion, 'object': 'chat.completion.chunk', 'choices': [choice]}
                        self.wfile.write(('data: ' + json.dumps(chunk) + '\n\n').encode())
                        self.wfile.flush()
                    self.wfile.write(b'data: [DONE]\n\n')
                except (ValueError, TypeError, OSError) as error:
                    allowed = {'fixture request boundary refused', 'fixture request was truncated',
                               'required fixture tools were not offered by the installed host',
                               'fixture received a foreign model request', 'fixture request bound exceeded',
                               'fixture requires structured chat messages and tools', 'fixture received malformed chat messages'}
                    reason = str(error) if str(error) in allowed else type(error).__name__
                    with fixture.lock:
                        if len(fixture.errors) < 16:
                            fixture.errors.append(reason)
                            fixture.refusals.append(_request_shape(request))
                    self.respond(400, {'error': 'fixture-request-refused'})

        # The kernel picks a free loopback port; the GUI case types the bound
        # endpoint, so no fixed port can collide with another listener.
        self.server = ThreadingHTTPServer(('127.0.0.1', 0), Handler)
        self.server.daemon_threads = True
        self.base_url = gui_endpoint(self.server.server_port)
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()
        return self

    def __exit__(self, kind, value, traceback):
        self.server.shutdown()
        self.server.server_close()
        self.thread.join(timeout=5)
        if self.thread.is_alive():
            raise RuntimeError('fixture provider failed to stop')
