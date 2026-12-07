"""Offer the selected, unchanged DEB from a locally signed preview source on the disposable runner."""
import os
from pathlib import Path
import shutil
import tempfile

from .desktop import fresh
from ..native_repositories import apt_indexes
from ..openpgp import ephemeral

SOURCE = Path('/etc/apt/sources.list.d/paintedwolf-installed-rehearsal.sources')


def prepare(root, package, arch, command):
    if SOURCE.exists() or SOURCE.is_symlink():
        raise ValueError('preserve the existing system package source')
    repository = root / 'preview-repository'
    pool = repository / 'pool'
    pool.mkdir(parents=True)
    os.link(package, pool / package.name)
    public = repository / 'rehearsal-public.asc'
    with tempfile.TemporaryDirectory(dir=root, prefix='source-key-') as directory:
        catalog = ephemeral(Path(directory) / 'signer')
        apt_indexes(repository, 'preview', [arch], catalog, catalog.parent / 'rehearsal-secret.asc', True)
        shutil.copyfile(catalog.parent / 'rehearsal-public.asc', public)
    public.chmod(0o444)
    fresh(SOURCE, f'Types: deb\nURIs: {repository.as_uri()}\nSuites: preview\nComponents: main\n'
                  f'Architectures: {arch}\nSigned-By: {public}\n')
    try:
        command(['/usr/bin/apt-get', '-o', 'Dir::Etc::sourcelist=' + str(SOURCE),
                 '-o', 'Dir::Etc::sourceparts=-', '-o', 'APT::Get::List-Cleanup=false',
                 '-o', 'APT::Update::Error-Mode=any', 'update'])
    except Exception:
        SOURCE.unlink()
        raise
