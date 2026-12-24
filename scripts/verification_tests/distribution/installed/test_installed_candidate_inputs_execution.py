"""Native candidate bytes grant fixture identity without installed or publication authority."""
import hashlib
import json
from pathlib import Path
import shutil
import tempfile
import unittest
from unittest.mock import Mock, patch

from linux_release.campaign import candidate_inputs as owner
from linux_release.candidate_inventory import inventory as candidate_inventory
from linux_release.support_matrix import package_extensions
from release_preparation import STAMP, content_digest, inventory


class CandidateInstalledInputsTests(unittest.TestCase):
    def fixture(self, root, partial=False, include_pacman=False):
        payload=root/'artifact'
        payload.mkdir()
        source={'source_commit':'a'*40,'source_tree':'b'*40,'version':'1.2.3','release_build':14,'channel':'stable'}
        run={'id':11,'head_sha':'c'*40,'repository':{'id':7,'full_name':'owner/repo'},'head_repository':{'id':7},
             'referenced_workflows':[{'path':'owner/repo/.github/workflows/release-prepare.yml@refs/heads/main','sha':'c'*40}],
             'head_branch':'main',
             'event':'workflow_dispatch','status':'completed','conclusion':'failure' if partial else 'success','run_attempt':1}
        selection={'artifact_id':12,'artifact_bytes':100,'artifact_sha256':'d'*64}
        rows=[]
        for family,extension in package_extensions().items():
            if partial and family=='pacman' and not include_pacman:
                continue
            name='painted-wolf-code_v1.2.3_linux-aarch64.'+extension
            raw=('actual '+family+' selected bytes').encode()
            (payload/name).write_bytes(raw)
            row={'file':name,'sha256':hashlib.sha256(raw).hexdigest(),'bytes':len(raw)}
            if partial:
                row['source_path']='lycaon-den/src-tauri/target/aarch64-unknown-linux-gnu/release/bundle/'+family+'/'+name
            else:
                row.update(family=family,architecture='aarch64')
            rows.append(row)
        if partial:
            document={'format_version':1,'scope':'partial-build-diagnostics','source_commit':'a'*40,'source_tree':'b'*40,
                      'controller_commit':'c'*40,'complete_candidate':False,'installed_qualified':False,
                      'publication_authority':False,'packages':rows}
            (payload/'diagnostics.json').write_text(json.dumps(document))
        else:
            document={'format_version':1,'source_commit':'a'*40,'version':'1.2.3','platform':'linux-aarch64',
                      'architecture':'aarch64','packages':rows,'qualification_status':'unverified','published':False}
            (payload/'candidate-packages.json').write_text(json.dumps(document))
            self.stamp(payload)
        return payload,source,run,selection

    def stamp(self, payload, commit='a'*40):
        files=inventory(payload)
        (payload/STAMP).write_text(json.dumps({'format_version':1,'name':'prepared-linux-aarch64','kind':'linux-packages',
                                               'source_commit':commit,'source_tree':'b'*40,
                                               'digest':content_digest(files),'files':files}))

    def prepare(self, root, fixture, partial=False, with_nix_source_build=False):
        payload,source,run,selection=fixture
        with patch.object(owner,'artifact_for_run',return_value=selection),patch.object(owner,'facts',return_value=source), \
                patch.object(owner,'download',side_effect=lambda _,destination:shutil.copytree(payload,destination)):
            return owner.prepare(lambda _:run,'owner/repo',7,11,12,'c'*40,root/'source','a'*40,'b'*40,
                                 'arm64',root/'prepared',partial=partial,with_nix_source_build=with_nix_source_build)

    def test_complete_candidate_retains_exact_three_families_without_qualification_claim(self):
        with tempfile.TemporaryDirectory() as temporary:
            root=Path(temporary)
            fixture=self.fixture(root)
            report=self.prepare(root,fixture)
            final=json.loads((root/'prepared/final-artifacts.json').read_text())
            self.assertEqual({row['installation'] for row in final['artifacts']},{'deb','rpm','pacman'})
            self.assertFalse(report['qualification_authority'])
            self.assertFalse(report['publication_authority'])
            self.assertFalse(report['partial'])
            for row in final['artifacts']:
                path=root/'prepared/packages'/row['id']
                self.assertEqual(hashlib.sha256(path.read_bytes()).hexdigest(),row['identity']['sha256'])
                self.assertEqual(path.stat().st_mode & 0o777,0o600)

    def test_complete_candidate_records_selected_nix_source_build_and_partial_never_does(self):
        for partial in (False, True):
            with self.subTest(partial=partial), tempfile.TemporaryDirectory() as temporary:
                root = Path(temporary)
                proof = {"closure_digest": "sha256:" + "a" * 64}
                with patch("linux_release.campaign.nix_source_build.select", return_value=proof) as select:
                    report = self.prepare(root, self.fixture(root, partial), partial, with_nix_source_build=True)
                self.assertEqual(select.call_count, 0 if partial else 1)
                self.assertEqual(report.get("nix_source_build"), None if partial else proof)

    def test_prepared_candidates_require_exact_inventory_and_package_fields(self):
        with tempfile.TemporaryDirectory() as temporary:
            payload, source, _, _ = self.fixture(Path(temporary))
            path = payload / "candidate-packages.json"
            actual = candidate_inventory(payload, "linux-aarch64", "aarch64", "1.2.3", source["source_commit"])
            self.assertEqual(actual, json.loads(path.read_text()))
            self.assertEqual(owner.package_rows(payload, source, "c"*40, "arm64", False), actual["packages"])
            for level in ("inventory", "package"):
                for change in ("missing", "extra"):
                    with self.subTest(level=level, change=change):
                        document = json.loads(json.dumps(actual))
                        record = document if level == "inventory" else document["packages"][0]
                        if change == "missing":
                            del record["published" if level == "inventory" else "bytes"]
                        else:
                            record["publication_authority"] = True
                        path.write_text(json.dumps(document))
                        self.stamp(payload)
                        with self.assertRaises(ValueError):
                            owner.package_rows(payload, source, "c"*40, "arm64", False)

    def test_partial_diagnostics_can_feed_functional_cases_but_remain_explicitly_partial(self):
        with tempfile.TemporaryDirectory() as temporary:
            root=Path(temporary)
            report=self.prepare(root,self.fixture(root,True),True)
            final=json.loads((root/'prepared/final-artifacts.json').read_text())
            self.assertEqual({row['installation'] for row in final['artifacts']},{'deb','rpm'})
            self.assertTrue(report['partial'])
            self.assertIs(report['qualification_authority'],False)

    def test_partial_pacman_retains_final_bytes_without_candidate_authority(self):
        with tempfile.TemporaryDirectory() as temporary:
            root=Path(temporary)
            report=self.prepare(root,self.fixture(root,True,include_pacman=True),True)
            final=json.loads((root/'prepared/final-artifacts.json').read_text())
            self.assertEqual({row['installation'] for row in final['artifacts']},{'deb','rpm','pacman'})
            row=next(row for row in final['artifacts'] if row['installation']=='pacman')
            package=root/'prepared/packages'/row['id']
            self.assertEqual(hashlib.sha256(package.read_bytes()).hexdigest(),row['identity']['sha256'])
            self.assertIs(report['partial'],True)
            self.assertIs(report['qualification_authority'],False)
            self.assertIs(report['publication_authority'],False)

    def test_partial_pacman_cannot_use_another_archive_extension_or_cpu(self):
        for mutation in ('extension','cpu'):
            with self.subTest(mutation=mutation),tempfile.TemporaryDirectory() as temporary:
                root=Path(temporary)
                fixture=self.fixture(root,True,include_pacman=True)
                document_path=fixture[0]/'diagnostics.json'
                document=json.loads(document_path.read_text())
                row=next(row for row in document['packages'] if '/pacman/' in row['source_path'])
                if mutation=='extension':
                    row['source_path']=row['source_path'].replace('.pkg.tar.zst','.pkg.tar.xz')
                else:
                    row['source_path']=row['source_path'].replace('aarch64-unknown-linux-gnu','x86_64-unknown-linux-gnu')
                document_path.write_text(json.dumps(document))
                with self.assertRaises(ValueError):
                    self.prepare(root,fixture,True)
                self.assertFalse((root/'prepared').exists())

    def test_wrong_source_cpu_and_tampered_bytes_refuse_without_retained_output(self):
        for mutation in ('source','cpu','bytes'):
            with self.subTest(mutation=mutation),tempfile.TemporaryDirectory() as temporary:
                root=Path(temporary)
                fixture=self.fixture(root)
                payload=fixture[0]
                if mutation=='source':
                    self.stamp(payload,'e'*40)
                elif mutation=='cpu':
                    path=payload/'candidate-packages.json'
                    document=json.loads(path.read_text());document['architecture']='x86_64';path.write_text(json.dumps(document))
                    self.stamp(payload)
                else:
                    next(payload.glob('*.deb')).write_bytes(b'changed')
                with self.assertRaises(ValueError):
                    self.prepare(root,fixture)
                self.assertFalse((root/'prepared').exists())

    def test_unrelated_failed_or_fork_run_cannot_query_candidate_artifacts(self):
        with tempfile.TemporaryDirectory() as temporary:
            _,_,run,_=self.fixture(Path(temporary))
            for key,value in [('head_sha','e'*40),('head_branch','feature'),('conclusion','failure'),
                              ('head_repository',{'id':99}),('referenced_workflows',[])]:
                with self.subTest(key=key),patch.object(owner,'artifact_for_run') as artifact:
                    with self.assertRaises(ValueError):
                        owner.select(lambda _:{**run,key:value},'owner/repo',7,11,12,'c'*40,'arm64',False)
                    artifact.assert_not_called()

    def test_requests_accept_main_dispatch_schedule_and_landable_pull_requests(self):
        with tempfile.TemporaryDirectory() as temporary:
            _,_,base,_=self.fixture(Path(temporary))
            reference={'path':'owner/repo/.github/workflows/release-prepare.yml@refs/pull/7/merge','sha':'c'*40}
            pull={**base,'event':'pull_request','head_branch':'feature','head_sha':'e'*40,
                  'pull_requests':[{'number':7,'base':{'ref':'main'}}],'referenced_workflows':[reference]}
            for run in (base,{**base,'event':'schedule'},pull):
                with self.subTest(run=run),patch.object(owner,'artifact_for_run',return_value={'artifact_id':12}) as artifact:
                    result=owner.select(lambda _:run,'owner/repo',7,11,12,'c'*40,'arm64',False)
                    self.assertEqual(result['controller_commit'],'c'*40)
                    self.assertEqual(artifact.call_args.args[4],run['head_sha'])
            mutations=[{'pull_requests':[]},{'pull_requests':[{'base':{'ref':'feature'}}]},
                       {'referenced_workflows':[]},{'referenced_workflows':[reference,reference]},
                       {'referenced_workflows':[{**reference,'sha':'f'*40}]},
                       {'referenced_workflows':[{**reference,'path':'foreign/repo/.github/workflows/release-prepare.yml@main'}]},
                       {'referenced_workflows':[{**reference,'path':'owner/repo/.github/workflows/other.yml@main'}]},
                       {'head_sha':'short'}]
            for changed in mutations:
                with self.subTest(changed=changed),patch.object(owner,'artifact_for_run') as artifact:
                    with self.assertRaises(ValueError):
                        owner.select(lambda _:{**pull,**changed},'owner/repo',7,11,12,'c'*40,'arm64',False)
                    artifact.assert_not_called()
            for changed in ({'event':'push'},{'event':'schedule','head_branch':'feature'}):
                with self.subTest(changed=changed),patch.object(owner,'artifact_for_run') as artifact:
                    with self.assertRaises(ValueError):
                        owner.select(lambda _:{**base,**changed},'owner/repo',7,11,12,'c'*40,'arm64',False)
                    artifact.assert_not_called()

    def test_pr_artifact_server_head_and_built_controller_are_independently_bound(self):
        with tempfile.TemporaryDirectory() as temporary:
            _,_,run,_=self.fixture(Path(temporary))
            run.update(event='pull_request',head_sha='e'*40,pull_requests=[{'base':{'ref':'main'}}],
                       referenced_workflows=[{'path':'owner/repo/.github/workflows/release-prepare.yml@merge','sha':'c'*40}])
            producer=dict(id=11,head_sha='e'*40,repository_id=7,head_repository_id=7)
            artifact=dict(id=12,name='prepared-linux-aarch64',expired=False,size_in_bytes=100,
                          digest='sha256:'+'d'*64,workflow_run=producer)
            for changes in ({},{'head_sha':'c'*40},{'repository_id':8},{'head_repository_id':8},{'id':12}):
                selected={**artifact,'workflow_run':{**producer,**changes}}
                api=lambda path: run if path.endswith('/runs/11') else {'artifacts':[selected]}
                with self.subTest(changes=changes):
                    if changes:
                        with self.assertRaises(ValueError):
                            owner.select(api,'owner/repo',7,11,12,'c'*40,'arm64',False)
                    else:
                        result=owner.select(api,'owner/repo',7,11,12,'c'*40,'arm64',False)
                        self.assertEqual(result['controller_commit'],'c'*40)
                        self.assertEqual(result['artifact_sha256'],'d'*64)
