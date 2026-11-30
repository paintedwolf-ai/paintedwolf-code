import asyncio
import sys
import time
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).parent / "deps"))
from branch_test_api import API_VERSION
from endpoint import lifespan, stream


class EndpointSuite(unittest.TestCase):
    def test_01_authorization(self):
        async def exercise():
            async with lifespan() as client:
                self.assertEqual(client["Authorization"], "fixture")
        asyncio.run(exercise())

    def test_02_stream_connect_disconnect(self):
        async def exercise():
            async with lifespan():
                inbound = asyncio.Queue()
                outbound = asyncio.Queue()
                task = asyncio.create_task(stream(inbound.get, outbound.put))
                try:
                    start = await asyncio.wait_for(outbound.get(), timeout=2)
                    self.assertEqual(start["status"], 200)
                    self.assertIn((b"content-type", b"text/event-stream"), start["headers"])
                    body = await asyncio.wait_for(outbound.get(), timeout=2)
                    self.assertTrue(body["more_body"])
                    self.assertFalse(task.done())
                finally:
                    await inbound.put({"type": "http.disconnect"})
                    await asyncio.wait_for(task, timeout=2)
        asyncio.run(exercise())

    def test_03_project_dependency(self):
        self.assertEqual(API_VERSION, "1.0")
        if Path("observe-before-exit").exists():
            deadline = time.monotonic() + 20
            while not Path("release-output").exists():
                if time.monotonic() >= deadline:
                    self.fail("observer did not release the suite")
                time.sleep(0.02)

    def test_04_lifespan_rejects_cross_task_teardown(self):
        async def exercise():
            context = lifespan()
            await context.__aenter__()
            with self.assertRaisesRegex(RuntimeError, "different task"):
                await asyncio.create_task(context.__aexit__(None, None, None))
        asyncio.run(exercise())
