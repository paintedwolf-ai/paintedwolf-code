"""Release order: gates before publication, the selected source in every checkout, and halts that
prepare every withdrawal before changing anything."""
import unittest

from verification_tests.ci.workflows import evaluate, render, taskfile, truthy, workflow

SOURCE, CONTROLLER, BOUND_CONTROLLER = "s" * 40, "c" * 40, "m" * 40
CONTEXT = {"needs": {"classify": {"outputs": {"source_sha": SOURCE, "controller_sha": BOUND_CONTROLLER}}},
           "steps": {"source": {"outputs": {"source_sha": SOURCE, "controller_sha": BOUND_CONTROLLER}}},
           "inputs": {"controller_sha": BOUND_CONTROLLER, "source_sha": SOURCE},
           "github": {"workflow_sha": CONTROLLER, "sha": "t" * 40}}
# Diagnostic replay skips classify and runs directly on its workflow revision.
REPLAY_JOBS = {"replay-bundle-upgrade"}
# Non-privileged jobs that check out the bound controller first and detach to the bound source via admission.
ADMITTED_SOURCE_JOBS = {"classify", "compatibility"}
HALT_MUTATIONS = (("release:halt", "--apply-prepared"), ("scripts.linux_release.repository_withdrawal", "apply"),
                  ("scripts.nix_cache.release_lane", "withdraw"), ("scripts/release_withdrawal.py", "apply"))
HALT_PREPARATIONS = ("linux_plan", "ledger_plan", "feed_plan", "nix_plan", "distribution_plan")


def classified(publish):
    return {"needs": {"classify": {"outputs": {"publish": publish}}}, "inputs": {"rehearsal_run_id": ""}}


def halted(dry_run=False, barrier="success", signed="success"):
    return {"inputs": {"dry_run": dry_run},
            "needs": {"halt": {"outputs": {"barrier": barrier}}, "sign-native-restore": {"result": signed}}}


def mutates(step):
    return any(step.invokes(program, argument) for program, argument in HALT_MUTATIONS)


class ReleaseGateLaws(unittest.TestCase):
    def setUp(self):
        self.jobs = workflow("release").jobs

    def test_qualified_source_and_compatibility_gate_every_publication(self):
        gates = self.jobs["ship-gates"]
        self.assertLessEqual({"classify", "compatibility"}, gates.ancestors())
        self.assertTrue(truthy(evaluate(gates.condition, classified("true"), "failure")))
        self.assertFalse(truthy(evaluate(gates.condition, classified("true"), "cancelled")))
        self.assertLessEqual({"classify", "compatibility"}, set(self.jobs["build-release"].needs))
        self.assertEqual(self.jobs["build-release"].condition, "")
        # Publishing admits only a source that qualification verified.
        (admission,) = [step for step in self.jobs["classify"].steps if step.invokes("scripts/release-source-validate.sh")]
        self.assertTrue(admission.invokes("scripts/ci_verification.py", "verified"))
        self.assertEqual((admission.condition, admission.continues), ("", False))
        for name, job in self.jobs.items():
            if job.environment == "release-publication":
                self.assertIn("ship-gates", job.ancestors(), name)

    def test_a_dry_run_publishes_nothing(self):
        for name in ("publish-artifacts", "publish-immutable"):
            self.assertFalse(render(self.jobs[name].condition, classified("false")), name)
            self.assertTrue(render(self.jobs[name].condition, classified("true")), name)
        for name in ("update-cask", "notify-website", "activate-updater", "publish-github-release"):
            self.assertIn("publish-immutable", self.jobs[name].ancestors(), name)

    def test_the_mutable_pointer_moves_last_and_the_mirror_never_gates_it(self):
        pointer = {name for name, job in self.jobs.items()
                   if any(step.invokes("scripts/release-r2-publish-pointer.sh") or
                          step.invokes("scripts.release_distribution_contract.channels", "activate")
                          for step in job.steps)}
        self.assertEqual(pointer, {"activate-updater"})
        activation = self.jobs["activate-updater"].ancestors()
        self.assertLessEqual({"publish-immutable", "update-cask", "notify-website"}, activation)
        self.assertNotIn("publish-github-release", activation)
        self.assertIn("activate-updater", self.jobs["publish-github-release"].ancestors())
        deposit = self.jobs["publish-artifacts"].steps
        advance = next(index for index, step in enumerate(deposit)
                       if step.invokes("scripts/release_distribution.py", "advance"))
        puts = [index for index, step in enumerate(deposit) if step.invokes("scripts/release-r2-immutable-put.sh")]
        self.assertTrue(puts)
        self.assertLess(advance, min(puts))

    def test_the_release_token_is_read_only_and_the_signed_build_writes_nothing(self):
        self.assertEqual(workflow("release").permissions, {"contents": "read"})
        build = self.jobs["build-release"]
        self.assertFalse({level for level in (build.permissions or {}).values()} & {"write"})
        for step in build.steps:
            for argv in step.commands():
                self.assertNotIn(argv[:2], (["git", "push"], ["gh", "pr"]))

    def test_published_compatibility_checks_run_unconditionally_before_any_build(self):
        classify = self.jobs["classify"]
        baseline = [step for step in classify.steps if step.invokes("scripts/release-compatibility-baseline.py")]
        self.assertTrue(baseline)
        compatibility = self.jobs["compatibility"]
        guards = [step for step in compatibility.steps if step.tasks() & {"release:preflight", "openapi:diff"}]
        self.assertEqual({task for step in guards for task in step.tasks()}, {"release:preflight", "openapi:diff"})
        for step in baseline + guards:
            self.assertEqual((step.condition, step.continues), ("", False))
        provisioning = {"./.github/actions/setup-verification", "./.github/actions/setup-bialy"}
        self.assertFalse({step.action() for step in compatibility.steps} & provisioning)
        self.assertFalse({task for step in compatibility.steps for task in step.tasks()} & {"setup-dev", "build:lycaon-dev"})

    def test_qualification_verifies_the_upgrade_corpus_and_rehearses_the_upgrade(self):
        self.assertIn("./.github/workflows/nightly-verification.yml",
                      {job.raw.get("uses") for job in workflow("qualification").jobs.values()})
        self.assertIn("./.github/workflows/platform-verification.yml",
                      {job.raw.get("uses") for job in workflow("nightly-verification").jobs.values()})
        steps = [step for job in workflow("platform-verification").jobs.values() for step in job.steps]
        preflight = next(index for index, step in enumerate(steps) if step.invokes("release:preflight", "--source-corpus", "--reuse-sidecar"))
        rehearsal = next(index for index, step in enumerate(steps) if "upgrade:rehearse" in step.tasks())
        self.assertLess(preflight, rehearsal)
        # Both run whenever the sidecar they reuse was built, even after an earlier step failed.
        built = {"steps": {"browser": {"outcome": "success"}}}
        for step in (steps[preflight], steps[rehearsal]):
            self.assertTrue(truthy(evaluate(step.condition or "success()", built, "failure")))
            self.assertFalse(step.continues)

    def test_reused_nightly_still_requires_the_prepared_sidecar_and_versioned_corpus(self):
        jobs = workflow("qualification").jobs
        reused = {"needs": {"selection": {"outputs": {"nightly-run-id": "123"}}}}
        self.assertFalse(truthy(evaluate(jobs["verification"].condition, reused)))
        self.assertIn("custody", jobs["qualification"].needs)
        custody = jobs["custody"]
        self.assertEqual((custody.condition, custody.continues), ("", False))
        self.assertIn("preparation", custody.needs)
        step = next(step for step in custody.steps
                    if step.invokes("release:preflight", "--require-corpus", "--sidecar", "$RUNNER_TEMP/unsigned-release/pw"))
        self.assertEqual((step.condition, step.continues), ("", False))

    def test_qualification_static_provisions_bundled_git_before_compatibility_check(self):
        steps = workflow("qualification").jobs["static"].steps
        fetch_indices = [index for index, step in enumerate(steps) if "gitengine:fetch" in step.tasks()]
        compat_indices = [index for index, step in enumerate(steps)
                          if step.invokes("release:preflight", "--compatibility-only")]
        self.assertTrue(fetch_indices, "qualification static job must provision bundled git via gitengine:fetch")
        self.assertTrue(compat_indices, "qualification static job must run release:preflight --compatibility-only")
        self.assertLess(min(fetch_indices), min(compat_indices))
        for index in fetch_indices + compat_indices:
            self.assertEqual((steps[index].condition, steps[index].continues), ("", False))


class ReleaseCheckoutLaws(unittest.TestCase):
    def test_every_checkout_binds_the_selected_source_or_its_trusted_controller(self):
        for wf_name in ("release", "release-linux-delivery"):
            for name, job in workflow(wf_name).jobs.items():
                for index, step in enumerate(job.checkouts()):
                    if step.inputs.get("repository"):
                        continue
                    with self.subTest(workflow=wf_name, job=name, checkout=index):
                        ref = render(step.inputs.get("ref", ""), CONTEXT)
                        if wf_name == "release" and name in REPLAY_JOBS:
                            self.assertEqual(ref, CONTROLLER)
                        else:
                            # Static refs/heads/main checkout avoids CodeQL untrusted-ref findings,
                            # and every downstream job immediately binds the immutable controller_sha
                            # via ci_policy.qualification_source checkout-controller.
                            self.assertEqual(ref, "refs/heads/main")
                if wf_name == "release" and name in ADMITTED_SOURCE_JOBS:
                    self.assertTrue(any("ci_policy.qualification_source" in step.modules() for step in job.steps), name)
                if not (wf_name == "release" and name in {"classify"} | REPLAY_JOBS) and job.checkouts():
                    bind_steps = [step for step in job.steps
                                  if "ci_policy.qualification_source" in step.modules()
                                  and "checkout-controller" in step.raw.get("run", "")]
                    self.assertTrue(bind_steps, f"{wf_name}.{name} must bind immutable controller_sha")
                    self.assertTrue(any(render(step.env.get("CONTROLLER_SHA", ""), CONTEXT) == BOUND_CONTROLLER
                                        for step in bind_steps), f"{wf_name}.{name}")
                if job.environment in {"release-signing", "release-publication"}:
                    # Privileged signing and publication jobs never detach the workspace to candidate code.
                    for step in job.steps:
                        if "ci_policy.qualification_source" in step.modules() and "checkout-source" in step.raw.get("run", ""):
                            self.assertIn("--target", step.raw.get("run", ""), f"{wf_name}.{name}")
        delivery_call = workflow("release").jobs["linux-delivery"].raw["with"]
        self.assertEqual(delivery_call["controller_sha"], "${{ needs.classify.outputs.controller_sha }}")
        self.assertIs(workflow("release-linux-delivery").trigger("workflow_call")["inputs"]["controller_sha"]["required"], True)

    def test_rehearsal_checkouts_are_single_immutable_and_credential_free(self):
        jobs = workflow("release").jobs
        for name in ("prepare-bundle-upgrade", "bundle-upgrade", *REPLAY_JOBS):
            paths = [step.inputs.get("path", "") for step in jobs[name].checkouts()]
            self.assertTrue(paths, name)
            self.assertEqual(len(paths), len(set(paths)), name)
            for step in jobs[name].checkouts():
                self.assertEqual(step.inputs.get("persist-credentials"), "false", name)
                self.assertFalse(step.inputs.get("repository"), name)


class ReleaseHaltLaws(unittest.TestCase):
    def setUp(self):
        self.halt = workflow("release-halt")
        self.jobs = self.halt.jobs

    def test_a_halt_is_manual_serialized_with_releases_and_publication_protected(self):
        self.assertEqual(set(self.halt.on), {"workflow_dispatch"})
        self.assertIn("dry_run", self.halt.dispatch_inputs())
        # A publishing release and a halt queue behind each other; a rehearsal runs apart.
        publishing = {"github": {"event_name": "push", "run_id": 7}, "inputs": {"rehearsal_run_id": ""}}
        release = workflow("release").raw["concurrency"]
        self.assertEqual(render(self.halt.raw["concurrency"]["group"], publishing), render(release["group"], publishing))
        self.assertIs(self.halt.raw["concurrency"]["cancel-in-progress"], False)
        effects = [job for job in self.jobs.values() if any(mutates(step) for step in job.steps)]
        self.assertTrue(effects)
        for job in effects:
            self.assertEqual(job.environment, "release-publication", job.name)

    def test_every_withdrawal_is_prepared_before_the_barrier_and_nothing_changes_before_it(self):
        halt = self.jobs["halt"]
        position = {step.id: index for index, step in enumerate(halt.steps) if step.id}
        selection = halt.steps[position["halt_selection"]]
        self.assertTrue(selection.invokes("scripts/release-halt-plan.py", "--select-only"))
        self.assertNotIn("FEED_SIGNING_KEYS_JSON", {key for key in halt.raw.get("env") or {}})
        barrier = halt.steps[position["halt_barrier"]]
        self.assertTrue(barrier.invokes("scripts.release_distribution_contract.halt_effects"))
        outcomes = {"steps": {step: {"outcome": f"outcome-{step}"} for step in position}}
        recorded = render(" ".join(barrier.env.values()), outcomes)
        for step in HALT_PREPARATIONS:
            self.assertLess(position["halt_selection"], position[step], step)
            self.assertLess(position[step], position["halt_barrier"], step)
            self.assertIn(f"outcome-{step}", recorded, step)
            # A preparation still runs when an unrelated one refused, so the barrier sees every refusal.
            context = {"steps": {name: {"outcome": "success"} for name in ("halt_selection", *HALT_PREPARATIONS)}}
            self.assertTrue(truthy(evaluate(halt.steps[position[step]].condition, context, "failure")), step)
        self.assertFalse(any(mutates(step) for step in halt.steps))
        self.assertEqual(render(halt.raw["outputs"]["barrier"], {"steps": {"halt_barrier": {"outcome": "x"}}}), "x")

    def test_every_halt_effect_waits_for_a_complete_barrier_and_a_real_run(self):
        signer, apply = self.jobs["sign-native-restore"], self.jobs["apply-halt"]
        self.assertIn(signer.name, apply.ancestors())
        for job in (signer, apply):
            self.assertTrue(truthy(evaluate(job.condition, halted())), job.name)
            for context in (halted(dry_run=True), halted(barrier="failure")):
                self.assertFalse(truthy(evaluate(job.condition, context)), job.name)
            self.assertFalse(truthy(evaluate(job.condition, halted(), "cancelled")), job.name)
        self.assertFalse(truthy(evaluate(apply.condition, halted(signed="failure"))))
        for program, argument in HALT_MUTATIONS:
            self.assertTrue(any(step.invokes(program, argument) for step in apply.steps), program)
        prepare = self.jobs["halt"].steps
        self.assertTrue(any(step.invokes("scripts.linux_release.repository_withdrawal", "prepare") for step in prepare))
        self.assertTrue(any(step.invokes("scripts.linux_release.repository_withdrawal", "apply", "--signed")
                            for step in apply.steps))


class PlatformAndLiveTestLaws(unittest.TestCase):
    def test_platform_verification_runs_seatbelt_on_macos_and_boots_the_upgrade_corpus(self):
        jobs = workflow("platform-verification").jobs.values()
        runners = {task: job.raw["runs-on"] for job in jobs for step in job.steps for task in step.tasks()}
        self.assertTrue(runners["test:seatbelt"].startswith("macos-"))
        self.assertIn("upgrade:corpus:boot", runners)
        for name in ("upgrade:corpus:seed", "upgrade:corpus:boot"):
            self.assertIn(name, taskfile())

    def test_the_credentialed_live_test_runs_only_in_its_own_scheduled_rehearsal(self):
        live = workflow("release-system-live-test")
        self.assertIn("schedule", live.on)
        tasks = {task for job in live.jobs.values() for step in job.steps for task in step.tasks()}
        self.assertIn("release:live-test", tasks)
        for job in live.jobs.values():
            if job.secrets():
                self.assertEqual(job.environment, "release-rehearsal", job.name)
                self.assertTrue(all(secret.startswith("RELEASE_TEST_") for secret in job.secrets()), job.name)
                write = next(index for index, step in enumerate(job.steps)
                             if any("scripts/release_storage/rehearsal.py" in argv and "--write-config" in argv
                                    for argv in step.commands()))
                run_task = next(index for index, step in enumerate(job.steps)
                                if any("./task" in argv for argv in step.commands()))
                cleanup = next(index for index, step in enumerate(job.steps)
                               if index > run_task and any(argv[:2] == ["rm", "-f"]
                               and any(arg.endswith("/.config/paintedwolf/release-rehearsal.json") for arg in argv[2:])
                               for argv in step.commands()))
                self.assertLess(write, run_task, job.name)
                self.assertTrue(truthy(evaluate(job.steps[cleanup].condition, {}, "failure")), job.name)
        for other in ("release", "release-halt", "nightly", "ci", "qualification"):
            spec = workflow(other)
            self.assertFalse(any(secret.startswith("RELEASE_TEST_") for job in spec.jobs.values()
                                 for secret in job.secrets()), other)
            self.assertNotIn("release:live-test", {task for job in spec.jobs.values() for step in job.steps
                                                   for task in step.tasks()}, other)
        for name, task in taskfile().items():
            if name != "release:live-test":
                callers = [entry.get("task") for entry in [*task.get("deps", []), *task.get("cmds", [])]
                           if isinstance(entry, dict)]
                self.assertNotIn("release:live-test", callers, name)


if __name__ == "__main__":
    unittest.main()
