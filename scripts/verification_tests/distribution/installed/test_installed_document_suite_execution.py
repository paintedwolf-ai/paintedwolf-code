"""Contracts for the document rehearsal's distinct OCR, GUI and format witnesses."""
import json
import runpy
import sys
from pathlib import Path
import struct
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import MagicMock, patch

from linux_release.installed_cases.document_suite import formats, raster, recovery, session, turn


FACTS = {"outcome": "completed", "idle": True, "codes": [], "call_id": "host-1", "message_id": "message-1"}
PROFILE = "eng+deu+fra+spa+rus+ara+chi_sim+jpn"


class RasterTests(unittest.TestCase):
    def test_fixture_generator_emits_the_checked_in_inventory(self):
        pillow = MagicMock()
        pillow.ImageFont.truetype.return_value.getlength.side_effect = lambda line: len(line) * 9
        canvas = pillow.Image.new.return_value
        destination = canvas.rotate.return_value
        with patch.dict(sys.modules, {"PIL": pillow}):
            runpy.run_path(str(raster.INPUTS / "generate.py"), run_name="__main__")
        names = [call.args[0].name for call in destination.save.call_args_list]
        self.assertEqual(set(names), {path.name for path in raster.INPUTS.glob("*.png")})
        self.assertEqual(len(names), 19)
        self.assertEqual([call.args[0] for call in canvas.rotate.call_args_list[:4]], [0, 90, 180, 270])
        self.assertIn("NotoSansCJK", pillow.ImageFont.truetype.call_args_list[-1].args[0])

    def test_exact_model_set_and_host_scaling(self):
        self.assertEqual(raster.language_profile(f"verified (languages: {PROFILE}) at fixture".encode()), PROFILE)
        for diagnostic in (b"unavailable", b"(languages: eng+eng)", b"(languages: eng)"):
            with self.assertRaises(ValueError):
                raster.language_profile(diagnostic)
        pgm, width, height = raster.host_pgm(b"P5\n2 1\n255\n\x00\xff", 2, 1)
        self.assertEqual((width, height), (8, 4))
        self.assertEqual(pgm, b"P5\n8 4\n255\n" + (b"\x00"*4 + b"\xff"*4)*4)
        large = b"P5\n1200 1\n255\n"+bytes(1200)
        self.assertEqual(raster.host_pgm(large, 1200, 1), (large, 1200, 1))
        with self.assertRaises(ValueError):
            raster.host_pgm(b"short", 2, 1)

    def test_tsv_geometry_bounds_confidence_and_process_failure(self):
        header = "\t".join(raster.TSV_HEADER)
        def probe(stdout, exit_code=0):
            result = {"stdout": stdout.encode(), "exit_code": exit_code, "timed_out": False, "output_limit": False}
            with patch.object(raster, "run", return_value=result):
                return raster.recognize({"install_root": "/owned"}, b"gray", (8, 4), "eng")
        data = header + "\n1\t1\t0\t0\t0\t0\t0\t0\t8\t4\t-1\t\n5\t1\t1\t1\t1\t1\t2\t1\t5\t3\t99\tText\n"
        self.assertEqual(probe(data)["words"], [{"text": "Text", "box": [2,1,5,3], "confidence": 99}])
        for content in ("unknown\n", data.replace("\t5\t3\t", "\t7\t3\t"), data.replace("\t99\t","\t101\t")):
            with self.assertRaises(ValueError):
                probe(content)
        with self.assertRaises(ValueError):
            probe(data, 1)

    def test_mixed_profile_accuracy_observations_and_model_health_are_independent(self):
        path = raster.INPUTS / "language-jpn.png"
        width, height = struct.unpack(">II", path.read_bytes()[16:24])
        pgm = f"P5\n{width} {height}\n255\n".encode() + bytes(width * height)
        def observe(host, single, mixed):
            with patch.object(raster, "read_image", return_value={"passed": True,"text": host}), \
                    patch.object(raster, "recognize", side_effect=[{"words": [1], "text": single}, {"words": [1], "text":mixed}]):
                return raster.observe_raster(path, "jpn", PROFILE, None, None, {}, lambda _: pgm)
        self.assertTrue(observe("AB", "春 の 花", "A B")["passed"])
        self.assertFalse(observe("AB", "春の花", "AB")["host_read_expected"])
        self.assertFalse(observe("AB", "other", "AB")["passed"])
        self.assertFalse(observe("AB", "春の花", "XY")["passed"])
        self.assertFalse(observe("", "春の花", "")["passed"])

    def test_fixed_raster_inventory_and_valid_next_image(self):
        with tempfile.TemporaryDirectory() as directory:
            ui = SimpleNamespace(workspace=Path(directory))
            cases=[]
            with patch.object(raster, "observe_raster", side_effect=lambda path,*args: {"fixture":path.stem,"passed":True}), \
                    patch.object(raster,"read_image", side_effect=[{"passed":True,"text":""},{"passed":True,"text":"Summer meadow"}]), \
                    patch.object(raster,"expect_png_rejection",side_effect=lambda t,p,n,c: {"fixture":n,"passed":True}):
                raster.verify(ui,None,{},PROFILE,cases,None)
            self.assertEqual(len(cases),24)
            self.assertEqual(len(list(Path(directory).glob("language-*.png"))),8)
            self.assertTrue(all(row["passed"] for row in cases))

    def test_host_image_requires_completed_png_of_expected_size(self):
        good=dict(format="png",width=2,height=3,text="OK")
        for update,expected in (({},True),({"width":9},False),({"screening_gap":"ocr_failed"},False),({"text":3},False)):
            with patch.object(raster,"submit",return_value=(FACTS,dict(good,**update))):
                self.assertEqual(raster.read_image(None,None,Path("r.png"),(2,3))["passed"],expected)


class RecoveryTests(unittest.TestCase):
    stage = dict(backend="native-aot", engine_tag="selected", exit_code=0, clean_completion=True,
                 program_id="program", stage_execution_id="stage", execution_id="guest", receipt_id="guest",
                 initiating_tool="command", runtime_kind="bundled", requested_selection="bundled")

    def test_completed_stage_matches_program_receipt_engine_and_marker(self):
        body = dict(state="completed", status=0, program_id="program", stdout="unique\n", python_runtimes=[self.stage])
        with patch.object(recovery, "submit", return_value=(FACTS, body)) as submit:
            case = recovery.python_case(None, None, "pdf", "print('unique')", "selected", marker="unique")
        self.assertTrue(case["passed"])
        self.assertEqual(case["receipt_id"], "guest")
        tool, args = submit.call_args.args[-2:]
        self.assertEqual((tool, args["python_runtime"]), ("command", "bundled"))
        self.assertIn("print('unique')", args["command"])
        self.assertTrue(args["progress_update"]["replace"])
        for change in ({"engine_tag": "other"}, {"backend": "other"}, {"clean_completion": False},
                       {"runtime_kind": "path"}, {"program_id": "other"}, {"receipt_id": "other"}):
            row = dict(body, python_runtimes=[dict(self.stage, **change)])
            with self.subTest(change=change), patch.object(recovery, "submit", return_value=(FACTS, row)):
                self.assertFalse(recovery.python_case(None, None, "pdf", "code", "selected", marker="unique")["passed"])
        for row in (dict(body, stdout="foreign"), dict(body, status=1), dict(body, python_runtimes=[]),
                    dict(self.stage, stdout="unique")):
            with patch.object(recovery, "submit", return_value=(FACTS, row)):
                self.assertFalse(recovery.python_case(None, None, "pdf", "code", "selected", marker="unique")["passed"])

    def test_streamed_output_requires_a_complete_retained_line(self):
        total = 1_100_001
        window = dict(stream="stdout", total_bytes=total, omitted_bytes=total, ref="out", output_path="$output/program.stdout",
                      complete=True, truncated=True)
        body = dict(state="completed", status=0, program_id="program", stdout="", stdout_ref="out",
                    python_runtimes=[self.stage])
        for change, expected in (({}, True), ({"complete": False}, False), ({"ref": "another"}, False),
                                 ({"omitted_bytes": 0}, False), ({"total_bytes": total - 1}, False)):
            result = dict(body, outputs=[dict(window, **change)])
            with self.subTest(change=change), patch.object(recovery, "submit", return_value=(FACTS, result)):
                case = recovery.python_case(None, None, "output", "code", "selected", output_bytes=total)
                self.assertEqual(case["passed"], expected)
                self.assertEqual(case["output_retained"], expected)

    def test_recovery_reopens_the_previous_program_copy(self):
        program = "924f2240-3978-44a9-808a-c674956f1252"
        with patch.object(recovery, "submit", return_value=(FACTS, {})) as submit:
            recovery.python_case(None, None, "after-output", "print('ok')", "selected", readback=program)
            self.assertIn(f'< "$output/{program}.stdout"', submit.call_args.args[-1]["command"])
            with self.assertRaises(ValueError):
                recovery.python_case(None, None, "after-output", "code", "selected", readback="../foreign")
            self.assertEqual(submit.call_count, 1)

    def test_resource_refusal_must_come_from_the_selected_guest(self):
        for stop in ("PYTHON_WORK_LIMIT_EXCEEDED", "PYTHON_MEMORY_LIMIT_EXCEEDED"):
            stage = dict(self.stage, clean_completion=False, stop_code=stop)
            body = dict(state="rejected", program_id="program", refusal={"code": stop},
                        stop_code=stop, python_runtimes=[stage])
            for update, expected in (({}, True), ({"python_runtimes": []}, False), ({"stop_code": "other"}, False),
                                     ({"state": "refused"}, False),
                                     ({"python_runtimes": [dict(stage, engine_tag="other")]}, False)):
                with self.subTest(stop=stop, update=update), patch.object(
                        recovery, "submit", return_value=(dict(FACTS, outcome="rejected", codes=[stop]), dict(body, **update))):
                    case = recovery.python_case(None, None, "limit", "code", "selected", stop=stop)
                    self.assertEqual(case["passed"], expected)

    def test_rejected_image(self):
        with patch.object(recovery,"submit",return_value=(dict(FACTS,outcome="rejected",codes=["IMAGE_CORRUPTED"]),{})):
            self.assertTrue(recovery.expect_png_rejection(None,None,"empty.png","IMAGE_CORRUPTED")["passed"])

    def test_all_format_and_recovery_operations_and_persisted_read(self):
        with tempfile.TemporaryDirectory() as root:
            project=Path(root)
            manifest=project / "engine-root/portable-python/engine/artifact-manifest.json"
            manifest.parent.mkdir(parents=True)
            manifest.write_text(json.dumps({"engine_tag":"selected"}))
            ui=SimpleNamespace(workspace=project)
            cases=[]
            with patch.object(recovery,"python_case",side_effect=lambda t,p,n,c,tag,**kw: {"label":n,"code":c,**kw}), \
                    patch.object(recovery,"expect_png_rejection",return_value={"label":"oversized"}):
                recovery.verify(ui,None,{"install_root":root},cases)
            self.assertEqual(len(cases),16)
            self.assertEqual([r["label"] for r in cases[:6]],list(formats.FORMATS))
            self.assertEqual(cases[-1]["marker"],cases[-2]["marker"])
            self.assertIn("Document(",cases[-1]["code"])
            self.assertIn("except MemoryError", next(r["code"] for r in cases if r["label"]=="memory"))
            self.assertEqual(struct.unpack(">II",(project/"oversized-document.png").read_bytes()[16:24]),(4097,1))
            manifest.write_text('{"engine_tag":""}')
            with self.assertRaises(ValueError):
                recovery.verify(ui,None,{"install_root":root},[])


class TurnTests(unittest.TestCase):
    def test_result_is_bound_to_arguments_and_normalized_host_call(self):
        ui = MagicMock()
        ui.session_id = "session"
        ui.observations = {"project_id": "project"}
        fixture = SimpleNamespace()
        row = {"tool_call_id":"host","message_id":"m","outcome":"completed","codes":[],"content":'{"text":"good"}'}
        inputs = {"path": "fixture.png"}
        with patch.object(turn, "fixture_call_ids", side_effect=[{"old"},{"old"},{"old","host"}]) as ids, \
                patch.object(turn, "invocations", return_value=[dict(row,tool_call_id="old"),row]), \
                patch.object(turn.time, "sleep"), patch.object(turn, "_wait_session_idle", return_value=(True,"idle")):
            facts, body = turn.submit(ui, fixture, "view_image", inputs)
        self.assertEqual((facts["call_id"], body["text"]), ("host", "good"))
        self.assertEqual(fixture.calls, [{"name":"view_image","arguments":inputs}])
        self.assertTrue(fixture.call_id.startswith("document-"))
        self.assertTrue(all(call.args[-1] == inputs for call in ids.call_args_list))

    def test_duplicate_timeout_and_non_object_results(self):
        ui=MagicMock()
        for values in ([set(),{"one","two"}], [set(),set()]):
            with patch.object(turn, "fixture_call_ids",side_effect=values), \
                    patch.object(turn.time, "monotonic",side_effect=[0,0,101]), \
                    patch.object(turn.time, "sleep"), patch.object(turn,"invocations",return_value=[]), self.assertRaises(ValueError):
                turn.submit(ui,SimpleNamespace(),"command",{})
        for raw in ("rejected guidance", "[]"):
            row={"tool_call_id":"one","message_id":"m","outcome":"rejected","codes":["typed"],"content":raw}
            with patch.object(turn,"fixture_call_ids",side_effect=[set(),{"one"}]), \
                    patch.object(turn,"invocations",return_value=[row]), patch.object(turn,"_wait_session_idle",return_value=(True,"idle")):
                facts, body=turn.submit(ui,SimpleNamespace(),"command",{})
            self.assertEqual(body, {})
            self.assertEqual(facts["codes"], ["typed"])

    def test_provider_preserves_ordinary_no_tool_completion_and_sets_fixture_call_id(self):
        fixture = turn.DocumentProvider([{"name":"command","arguments":{}}])
        fixture.call_id = "document-id"
        args={"model":"installed-qualification","messages":[{"role":"user","content":"do it"}],
              "tools":[{"type":"function","function":{"name":"command"}}]}
        message=fixture.completion(args)["choices"][0]["message"]
        self.assertEqual(message["tool_calls"][0]["id"], "document-id")
        args["messages"].extend([message,{"role":"tool","tool_call_id":"document-id","content":"done"}])
        self.assertEqual(fixture.completion(args)["choices"][0]["finish_reason"], "stop")


class SessionTests(unittest.TestCase):
    def exercise(self, fail=False, diagnostic=None):
        app=MagicMock()
        app.observations={"capture_complete":True}
        app.streams.return_value={"stdout":b"stream"}
        app.request.return_value={"status":200}
        provider=MagicMock()
        provider.__enter__.return_value.errors=[]
        def formats_ok(_, __, *, binding, cases):
            if fail:
                raise ValueError("format unavailable")
            cases.extend([{"passed":True}]*16)
        def raster_ok(_, __, *, binding, combined, decode, cases):
            cases.extend([{"passed":True}]*24)
        with patch.object(session,"InstalledApp",return_value=app), \
                patch.object(session.DocumentProvider,"gui",return_value=provider), \
                patch.object(session,"GuiToolTurn"), patch.object(recovery,"verify",side_effect=formats_ok), \
                patch.object(raster,"verify",side_effect=raster_ok):
            result, streams=session.qualify({}, f"(languages: {PROFILE})".encode() if diagnostic is None else diagnostic, None)
        self.assertEqual(streams,{"document-stdout":b"stream"})
        self.assertEqual(result["raster_and_recovery"]["passed"], diagnostic is None)
        return result

    def test_actual_count_health_and_later_family_survive_a_failure(self):
        self.assertTrue(self.exercise()["passed"])
        result=self.exercise(fail=True)
        self.assertFalse(result["passed"])
        self.assertEqual(result["formats_and_recovery"]["error"], "format unavailable")


    def test_unavailable_ocr_profile_preserves_successful_python_format_evidence(self):
        result = self.exercise(diagnostic=b"no OCR profile")
        self.assertFalse(result["passed"])
        self.assertTrue(result["formats_and_recovery"]["passed"])
        self.assertIn("profile", result["raster_and_recovery"]["error"])
