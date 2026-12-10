"""The installed fixture drives ordinary provider transport without real model calls."""
import json
import unittest
import urllib.error
import urllib.request

from linux_release.installed_cases.provider import MODEL, GUI_API_KEY, ProviderFixture


class InstalledProviderTests(unittest.TestCase):
    def request(self, result=False):
        messages = [{'role': 'user', 'content': 'private fixture prompt'}]
        if result:
            messages += [
                {'role': 'assistant', 'tool_calls': [
                    {'id': 'qualification-0', 'type': 'function',
                     'function': {'name': 'command', 'arguments': '{}'}}]},
                {'role': 'tool', 'tool_call_id': 'qualification-0', 'content': 'private output'},
            ]
        return {'model': MODEL, 'messages': messages, 'tools': [
            {'type': 'function', 'function': {'name': 'command'}}]}

    def test_completion_requires_actual_tool_identity_and_structured_result(self):
        fixture = ProviderFixture([{'name': 'command', 'arguments': {'command': '/usr/bin/true'}}])
        first = fixture.completion(self.request())['choices'][0]
        self.assertEqual(first['finish_reason'], 'tool_calls')
        self.assertEqual(json.loads(first['message']['tool_calls'][0]['function']['arguments']),
                         {'command': '/usr/bin/true'})
        self.assertEqual(fixture.completion(self.request(True))['choices'][0]['finish_reason'], 'stop')
        # A trailing synthetic user message carrying alternating ToolImageCaption + image_url pairs
        # tied to the immediately preceding tool-result group completes the turn.
        caption_0 = '[tool:image] {"tool_call_id":"qualification-0","tool":"command","artifact_id":"art-0"}'
        visual_req = self.request(True)
        visual_req['messages'].append({
            'role': 'user',
            'content': [
                {'type': 'text', 'text': caption_0},
                {'type': 'image_url', 'image_url': {'url': 'data:image/png;base64,AAAA'}},
            ],
        })
        self.assertEqual(fixture.completion(visual_req)['choices'][0]['finish_reason'], 'stop')
        self.assertIs(fixture.observations[-1]['completed'], True)
        # Multiple alternating ToolImageCaption + image_url pairs tied to a multi-tool result group also pass.
        multi_fixture = ProviderFixture([
            {'name': 'command', 'arguments': {'command': '/usr/bin/true'}},
            {'name': 'view_image', 'arguments': {'path': 'a.png'}},
        ])
        multi_req = {
            'model': MODEL,
            'tools': [
                {'type': 'function', 'function': {'name': 'command'}},
                {'type': 'function', 'function': {'name': 'view_image'}},
            ],
            'messages': [
                {'role': 'user', 'content': 'inspect both'},
                {'role': 'assistant', 'tool_calls': [
                    {'id': 'qualification-0', 'type': 'function', 'function': {'name': 'command', 'arguments': '{}'}},
                    {'id': 'qualification-1', 'type': 'function', 'function': {'name': 'view_image', 'arguments': '{}'}},
                ]},
                {'role': 'tool', 'tool_call_id': 'qualification-0', 'content': 'ok-0'},
                {'role': 'tool', 'tool_call_id': 'qualification-1', 'content': 'ok-1'},
                {'role': 'user', 'content': [
                    {'type': 'text', 'text': caption_0},
                    {'type': 'image_url', 'image_url': {'url': 'data:image/png;base64,AAAA'}},
                    {'type': 'text', 'text': '[tool:image] {"tool_call_id":"qualification-1","tool":"view_image","artifact_id":"art-1"}'},
                    {'type': 'image_url', 'image_url': {'url': 'data:image/png;base64,BBBB'}},
                ]},
            ],
        }
        self.assertEqual(multi_fixture.completion(multi_req)['choices'][0]['finish_reason'], 'stop')
        self.assertIs(multi_fixture.observations[-1]['completed'], True)
        # Uncaptioned adjacent user images, mismatched tool_call_id captions, malformed pair layouts,
        # and subsequent independent user messages must NEVER borrow completion from the earlier turn.
        for follow_up in [
            [
                {'role': 'user', 'content': [{'type': 'image_url', 'image_url': {'url': 'data:image/png;base64,AAAA'}}]},
            ],
            [
                {'role': 'user', 'content': [
                    {'type': 'text', 'text': 'look at this adjacent user image'},
                    {'type': 'image_url', 'image_url': {'url': 'data:image/png;base64,AAAA'}},
                ]},
            ],
            [
                {'role': 'user', 'content': [
                    {'type': 'text', 'text': '[tool:image] {"tool_call_id":"foreign-call","tool":"command"}'},
                    {'type': 'image_url', 'image_url': {'url': 'data:image/png;base64,AAAA'}},
                ]},
            ],
            [
                {'role': 'user', 'content': [
                    {'type': 'text', 'text': caption_0},
                    {'type': 'text', 'text': 'not an image_url'},
                ]},
            ],
            [
                {'role': 'user', 'content': [
                    {'type': 'text', 'text': caption_0},
                    {'type': 'image_url', 'image_url': {'url': 'data:image/png;base64,AAAA'}},
                ]},
                {'role': 'assistant', 'content': 'Fixture complete.'},
                {'role': 'user', 'content': 'independent second turn'},
            ],
            [
                {'role': 'assistant', 'content': 'Fixture complete.'},
                {'role': 'user', 'content': [
                    {'type': 'text', 'text': caption_0},
                    {'type': 'image_url', 'image_url': {'url': 'data:image/png;base64,BBBB'}},
                ]},
            ],
            [
                {'role': 'user', 'content': [
                    {'type': 'text', 'text': caption_0},
                    {'type': 'image_url', 'image_url': {'url': 'data:image/png;base64,AAAA'}},
                ]},
                {'role': 'user', 'content': [
                    {'type': 'text', 'text': caption_0},
                    {'type': 'image_url', 'image_url': {'url': 'data:image/png;base64,CCCC'}},
                ]},
            ],
            [
                {'role': 'user', 'content': 'plain text user message after tool'},
            ],
        ]:
            next_req = self.request(True)
            next_req['messages'].extend(follow_up)
            self.assertEqual(fixture.completion(next_req)['choices'][0]['finish_reason'], 'tool_calls')
            self.assertIs(fixture.observations[-1]['completed'], False)
        self.assertNotIn('private', json.dumps(fixture.observations))
        request = self.request()
        request['messages'][0]['content'] = 'tool result qualification-0'
        self.assertEqual(fixture.completion(request)['choices'][0]['finish_reason'], 'tool_calls')
        request['tools'] = []
        with self.assertRaises(ValueError):
            fixture.completion(request)

    def test_http_stream_and_models_use_bounded_owned_loopback_server(self):
        with ProviderFixture([{'name': 'command', 'arguments': {'command': '/usr/bin/true'}}]) as fixture:
            opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
            with opener.open(fixture.base_url + '/models', timeout=5) as response:
                self.assertEqual(json.load(response)['data'][0]['id'], MODEL)
            request = urllib.request.Request(fixture.base_url + '/chat/completions',
                data=json.dumps(dict(self.request(), stream=True)).encode(),
                headers={'Content-Type': 'application/json'})
            with opener.open(request, timeout=5) as response:
                raw = response.read()
                self.assertIn(b'"object": "chat.completion.chunk"', raw)
                self.assertIn(b'"index": 0', raw)
                self.assertTrue(raw.endswith(b'data: [DONE]\n\n'))
            with self.assertRaises(urllib.error.HTTPError) as error:
                opener.open(fixture.base_url + '/unknown', timeout=5)
            self.assertEqual(error.exception.code, 404)
            bad_req = urllib.request.Request(fixture.base_url + '/chat/completions',
                data=b'{}', headers={'Content-Type': 'application/json'})
            with self.assertRaises(urllib.error.HTTPError) as bad_err:
                opener.open(bad_req, timeout=5)
            self.assertEqual(bad_err.exception.code, 400)
            self.assertEqual(fixture.errors, ['fixture received a foreign model request'])
            self.assertEqual(fixture.refusals, [{'model_matches': False, 'stream': False, 'roles': None, 'tools': None}])
        self.assertFalse(fixture.thread.is_alive())

    def test_http_refusal_records_only_the_known_reason(self):
        with ProviderFixture([{'name': 'command', 'arguments': {}}]) as fixture:
            opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
            for raw in [json.dumps(dict(self.request(), model="private-fixture-text")).encode(), b"invalid JSON"]:
                request = urllib.request.Request(fixture.base_url + '/chat/completions', data=raw,
                                                 headers={'Content-Type':'application/json'})
                with self.assertRaises(urllib.error.HTTPError) as error:
                    opener.open(request, timeout=5)
                self.assertEqual(error.exception.code, 400)
                error.exception.close()
            self.assertEqual(fixture.errors, ['fixture received a foreign model request', 'JSONDecodeError'])

    def test_gui_text_only_naming_request_never_settles_a_tool_action(self):
        fixture = ProviderFixture.gui([{'name':'command','arguments':{}}])
        request = {'model':MODEL, 'messages':[{'role':'system','content':'Name the project.'},
                                               {'role':'user','content':'A public test.'}]}
        choice = fixture.completion(request)['choices'][0]
        self.assertEqual(choice['finish_reason'], 'stop')
        self.assertNotIn('tool_calls', choice['message'])
        self.assertEqual(fixture.observations[-1]['matched_tool_call_ids'], [])
        self.assertTrue(fixture.observations[-1]['text_only'])
        self.assertFalse(fixture.observations[-1]['completed'])
        with self.assertRaises(ValueError):
            fixture.completion(dict(request, tools=[{'type':'function','function':{'name':'other'}}]))

    def test_a_request_without_tools_is_answered_only_when_utility_answers_are_enabled(self):
        fixture = ProviderFixture([{'name': 'command', 'arguments': {}}])
        utility = dict(self.request(), tools=[])
        with self.assertRaises(ValueError):
            fixture.completion(utility)
        fixture.answers_utility = True
        answer = fixture.completion(utility)
        self.assertEqual(answer['choices'][0]['finish_reason'], 'stop')
        self.assertNotIn('tool_calls', answer['choices'][0]['message'])
        self.assertEqual([row.get('utility') for row in fixture.observations], [True])
        fixture.completion(self.request())
        self.assertEqual([row.get('utility') for row in fixture.observations], [True, None])

    def test_foreign_model_shapes_and_request_flood_are_refused(self):
        fixture = ProviderFixture([{'name': 'command', 'arguments': {}}])
        for request in [{}, {'model': MODEL, 'messages': ['invalid']}, dict(self.request(), model='foreign')]:
            with self.assertRaises(ValueError):
                fixture.completion(request)
        for _ in range(64):
            fixture.completion(self.request())
        with self.assertRaises(ValueError):
            fixture.completion(self.request())

    def test_http_rejection_retains_only_bounded_safe_reasons(self):
        with ProviderFixture([{'name': 'command', 'arguments': {}}]) as fixture:
            opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
            requests = [
                json.dumps(dict(self.request(), model='private foreign model')).encode(),
                b'private malformed JSON',
            ]
            for payload in requests:
                request = urllib.request.Request(fixture.base_url + '/chat/completions',
                    data=payload, headers={'Content-Type': 'application/json'})
                with self.assertRaises(urllib.error.HTTPError) as refused:
                    opener.open(request, timeout=5)
                self.assertEqual(refused.exception.code, 400)
            self.assertEqual(fixture.errors, ['fixture received a foreign model request', 'JSONDecodeError'])

    def test_gui_discovery_uses_existing_typed_litellm_model_info_protocol_only(self):
        with ProviderFixture([{'name': 'command', 'arguments': {}}]) as fixture:
            opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
            with self.assertRaises(urllib.error.HTTPError) as refused:
                opener.open(fixture.base_url + '/model/info', timeout=5)
            self.assertEqual(refused.exception.code, 404)
            fixture.gui_purpose = True
            request = urllib.request.Request(fixture.base_url + '/model/info',
                headers={'Authorization': 'Bearer ' + GUI_API_KEY})
            with opener.open(request, timeout=5) as response:
                row = json.load(response)['data'][0]
            self.assertEqual(row['model_name'], MODEL)
            self.assertIs(row['model_info']['supports_function_calling'], True)
            self.assertEqual(row['model_info']['mode'], 'chat')
            self.assertEqual(row['model_info']['max_input_tokens'], 131072)
            self.assertIs(row['model_info']['supports_vision'], False)
            self.assertEqual(fixture.discovery_observations, [{'kind': 'litellm-proxy',
                'model': MODEL, 'path': '/v1/model/info', 'structured_tools': True,
                'fixture_credential_observed': True}])
            fixture.supports_vision = True
            with opener.open(request, timeout=5) as response:
                vision_row = json.load(response)['data'][0]
            self.assertIs(vision_row['model_info']['supports_vision'], True)
            fixture.discovery_observations *= 64
            with self.assertRaises(urllib.error.HTTPError) as flooded:
                opener.open(request, timeout=5)
            self.assertEqual(flooded.exception.code, 429)

    def test_gui_factory_advertises_vision_only_when_explicitly_enabled(self):
        opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
        with ProviderFixture.gui([{'name': 'command', 'arguments': {}}]) as text_only:
            self.assertIs(text_only.gui_purpose, True)
            self.assertIs(text_only.supports_vision, False)
            req = urllib.request.Request(text_only.base_url + '/model/info',
                headers={'Authorization': 'Bearer ' + GUI_API_KEY})
            with opener.open(req, timeout=5) as response:
                self.assertIs(json.load(response)['data'][0]['model_info']['supports_vision'], False)
        with ProviderFixture.gui([{'name': 'view_image', 'arguments': {}}], vision=True) as visual:
            self.assertIs(visual.gui_purpose, True)
            self.assertIs(visual.supports_vision, True)
            req = urllib.request.Request(visual.base_url + '/model/info',
                headers={'Authorization': 'Bearer ' + GUI_API_KEY})
            with opener.open(req, timeout=5) as response:
                self.assertIs(json.load(response)['data'][0]['model_info']['supports_vision'], True)
