"""Complete maintainability observations, bound to the measured source tree."""
import hashlib
import json
from pathlib import Path
import re

from .budget_review import validate_review

DECLARATION = Path(__file__).resolve().parents[2] / 'lycaon/test/contract/maintainability/categories.json'
# How an artifact identity maps to measured paths: one file, a directory's immediate entries, a Go type
# across its package directory, or a Go package's memory.
SCOPES = frozenset({'file', 'directory', 'type', 'package'})


def _load():
    declared = json.loads(DECLARATION.read_text())
    suites, categories = declared.get('suites'), declared.get('categories')
    if not isinstance(suites, dict) or not isinstance(categories, dict) or not categories:
        raise ValueError('maintainability categories declare suites and categories')
    for name, suite in suites.items():
        if not isinstance(suite, dict) or not isinstance(suite.get('policy'), list) or not suite['policy']:
            raise ValueError(f'maintainability suite {name} declares its policy inputs')
    for name, category in categories.items():
        if (not isinstance(category, dict) or category.get('suite') not in suites
                or category.get('scope') not in SCOPES or type(category.get('shaped')) is not bool
                or (category['scope'] == 'package') != isinstance(category.get('lane'), str)):
            raise ValueError(f'maintainability category {name} declares its suite, scope, shape, and memory lane')
    return suites, categories


SUITES, CATEGORIES = _load()
MEMORY = frozenset(name for name, category in CATEGORIES.items() if category['scope'] == 'package')
LANES = {category['lane']: name for name, category in CATEGORIES.items() if category['scope'] == 'package'}


def scope(category):
    return CATEGORIES[category]['scope']


def shaped(category):
    return CATEGORIES[category]['shaped']


def policy_inputs(category):
    return SUITES[CATEGORIES[category]['suite']]['policy']


SHA = re.compile(r'[0-9a-f]{40}')


def digest(value):
    return hashlib.sha256(json.dumps(value, sort_keys=True, separators=(',', ':'), ensure_ascii=True).encode()).hexdigest()


def key(category, artifact):
    return digest(['maintainability', category, artifact])


def seal(report, source_sha, source_tree, base_sha):
    tracking = report['tracking']
    tracking.update(source_sha=source_sha, source_tree=source_tree, base_sha=base_sha)
    tracking['digest'] = digest({k: v for k, v in tracking.items() if k != 'digest'})
    return tracking


def relative(value):
    return (isinstance(value, str) and bool(value) and len(value) <= 1024
            and not value.startswith('/') and all(part not in {'', '.', '..'} for part in value.split('/'))
            and not any(ord(c) < 32 or c in '`\\' for c in value))


def validate(report, sha, tree):
    if not isinstance(report, dict) or report.get('suite') != 'maintainability':
        raise ValueError('not a maintainability report')
    snapshot = report.get('tracking')
    if not isinstance(snapshot, dict) or type(snapshot.get('schema_version')) is not int or snapshot.get('schema_version') != 1 or snapshot.get('complete') is not True:
        raise ValueError('missing complete tracking snapshot')
    for name, expected in [('source_sha', sha), ('source_tree', tree)]:
        if not isinstance(expected, str) or not SHA.fullmatch(expected) or snapshot.get(name) != expected:
            raise ValueError('snapshot source identity mismatch')
    if not isinstance(snapshot.get('base_sha'), str) or not SHA.fullmatch(snapshot['base_sha']):
        raise ValueError('invalid snapshot base')
    if snapshot.get('digest') != digest({k: v for k, v in snapshot.items() if k != 'digest'}):
        raise ValueError('snapshot digest mismatch')
    artifacts = snapshot.get('artifacts')
    if not isinstance(artifacts, list) or len(artifacts) > 10000:
        raise ValueError('invalid tracking artifacts')
    out = {}
    for row in artifacts:
        if not isinstance(row, dict) or row.get('category') not in CATEGORIES or not relative(row.get('id')):
            raise ValueError('invalid artifact identity')
        if type(row.get('touched')) is not bool:
            raise ValueError('invalid artifact touch status')
        if any(type(row.get(field)) is not int for field in ['measured', 'warn']):
            raise ValueError('invalid artifact measurement')
        # A category without a hard limit carries neither a limit nor an effective cap.
        bounded = row.get('limit') is not None
        if bounded and any(type(row.get(field)) is not int for field in ['limit', 'effective_cap']) \
                or not bounded and row.get('effective_cap') is not None:
            raise ValueError('invalid artifact measurement')
        if (not 0 < row['warn'] or row['measured'] <= row['warn']
                or bounded and not row['warn'] < row['limit'] <= row['effective_cap']):
            raise ValueError('invalid artifact thresholds')
        reason, sources = row.get('exception_reason'), row.get('sources')
        excepted = bounded and row['effective_cap'] > row['limit']
        if not isinstance(reason, str) or len(reason) > 4096 or excepted and not reason.strip():
            raise ValueError('invalid exception reason')
        if not isinstance(sources, list) or not sources or len(sources) > 1000 or not all(relative(s) for s in sources):
            raise ValueError('invalid artifact sources')
        spans = row.get('spans')
        if not isinstance(spans, list) or len(spans) > 10000:
            raise ValueError('invalid source spans')
        if scope(row['category']) == 'type' and not spans:
            raise ValueError('missing Go artifact source spans')
        for span in spans:
            if (not isinstance(span, dict) or span.get('file') not in sources
                    or type(span.get('first')) is not int or type(span.get('last')) is not int
                    or not 0 < span['first'] <= span['last']):
                raise ValueError('invalid source span')
        if 'shape' in row and (not shaped(row['category']) or not isinstance(row['shape'], str)
                               or not re.fullmatch('[0-9a-f]{64}', row['shape'])):
            raise ValueError('invalid artifact structural shape')
        if 'review' in row:
            validate_review(row['review'], row, relative, shaped(row['category']))
        identity = key(row['category'], row['id'])
        if identity in out:
            raise ValueError('duplicate tracking artifact')
        out[identity] = row
    return snapshot, out
