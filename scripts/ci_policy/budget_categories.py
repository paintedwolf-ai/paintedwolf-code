"""Maintainability tracking categories, as the maintainability contract's categories.json declares them once.

Each category names the suite that measures it, the scope its artifact identifies, and whether a review may
record its structural shape; each suite names the policy inputs that set its thresholds.
"""
import json
from pathlib import Path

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
