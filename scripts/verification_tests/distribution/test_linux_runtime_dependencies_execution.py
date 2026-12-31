"""The managed browser's ELF runtime and the APT adapter are hard package dependencies.

Distributions install recommendations and weak dependencies only by default, and minimal images
or `--no-install-recommends` drop them. A library the shipped browser loads, or the module the
configured-source query imports, must therefore be rendered into Depends/Requires by the real
assembler, never into Recommends.
"""

import importlib.util
import json
from pathlib import Path
import re
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[3]

# Each requirement is satisfied by any one of the named packages in a single dependency row.
REQUIRED = {
    "deb": {
        "NSS": {"libnss3"},
        "NSPR": {"libnspr4"},
        "ATK bridge": {"libatk-bridge2.0-0t64", "libatk-bridge2.0-0"},
        "GBM": {"libgbm1"},
        "xkbcommon": {"libxkbcommon0"},
        "ALSA": {"libasound2t64", "libasound2"},
        "APT adapter": {"python3-apt"},
        "FUSE helper": {"fuse3"},
        "Desktop portal": {"xdg-desktop-portal"},
        "Desktop portal backend": {"xdg-desktop-portal-gtk", "xdg-desktop-portal-backend"},
    },
    "rpm": {
        "NSS": {"nss"},
        "NSPR": {"nspr"},
        "ATK bridge": {"at-spi2-atk"},
        "GBM": {"mesa-libgbm"},
        "xkbcommon": {"libxkbcommon"},
        "ALSA": {"alsa-lib"},
        "FUSE helper": {"fuse3"},
        "Vulkan loader": {"vulkan-loader"},
        "Desktop portal": {"xdg-desktop-portal"},
        "Desktop portal backend": {"xdg-desktop-portal-gtk"},
    },
    "pacman": {
        "NSS": {"nss"},
        "NSPR": {"nspr"},
        "ATK bridge": {"at-spi2-core"},
        "GBM": {"mesa"},
        "xkbcommon": {"libxkbcommon"},
        "ALSA": {"alsa-lib"},
        "FUSE helper": {"fuse3"},
        "Desktop portal": {"xdg-desktop-portal"},
        "Desktop portal backend": {"xdg-desktop-portal-impl"},
    },
}
PACKAGE_NAME = re.compile(r"\s*([^\s(<>=]+)")


def assembler():
    spec = importlib.util.spec_from_file_location("linux_package_assemble", ROOT / "scripts/linux-package-assemble.py")
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def names(row):
    return {PACKAGE_NAME.match(alternative).group(1) for alternative in row.split("|")}


def satisfied(rows, accepted):
    return [row for row in rows if (row_names := names(row)) and row_names <= accepted]


def mentions_any(rows, accepted):
    return [row for row in rows if names(row) & accepted]


def control_field(text, field):
    for line in text.splitlines():
        if line.startswith(f"{field}: "):
            return [row.strip() for row in line[len(field) + 2:].split(",") if row.strip()]
    return []


def spec_field(text, field):
    return [line[len(field) + 2:].strip() for line in text.splitlines() if line.startswith(f"{field}: ")]


class LinuxRuntimeDependencyTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.assemble = assembler()
        cls.catalog = json.loads((ROOT / "packaging/linux/dependencies.json").read_text(encoding="utf-8"))

    def assert_hard(self, family, depends, recommends):
        for requirement, accepted in REQUIRED[family].items():
            with self.subTest(family=family, requirement=requirement):
                self.assertEqual(len(satisfied(depends, accepted)), 1, f"{family} must depend on {requirement} once")
                self.assertEqual(mentions_any(recommends, accepted), [], f"{family} must not merely recommend {requirement}")

    def test_unaccepted_alternative_does_not_satisfy_hard_dependency(self):
        self.assertEqual(satisfied(["python3-apt | python3"], {"python3-apt"}), [])
        self.assertEqual(satisfied(["libasound2t64 | libasound2"], {"libasound2t64", "libasound2"}),
                         ["libasound2t64 | libasound2"])

    def test_every_catalog_family_declares_the_runtime_it_loads(self):
        families = {key for key, value in self.catalog.items() if isinstance(value, dict)}
        self.assertEqual(families, set(REQUIRED), "a new package family must declare its browser runtime here")
        for family in sorted(families):
            rendered = self.assemble.rendered_dependencies(ROOT, family)
            self.assert_hard(family, rendered["depends"], rendered["recommends"])

    def test_rendered_deb_control_and_rpm_spec_carry_the_runtime_as_hard_dependencies(self):
        with tempfile.TemporaryDirectory() as directory:
            tree = Path(directory)
            shell = tree / "opt/painted-wolf-code/bin/painted-wolf-code"
            shell.parent.mkdir(parents=True)
            shell.write_text("fixture")
            bootstrap = tree / self.assemble.BOOTSTRAP['path'].lstrip('/')
            bootstrap.parent.mkdir(parents=True)
            bootstrap.write_text("fixture bootstrap")
            control = self.assemble.deb_control(ROOT, tree, "1.0.2~rc.1", "x86_64")
            spec = self.assemble.rpm_spec(ROOT, tree, "1.0.2~rc.1", 3)
        self.assert_hard("deb", control_field(control, "Depends"), control_field(control, "Recommends"))
        self.assert_hard("rpm", spec_field(spec, "Requires"), spec_field(spec, "Recommends"))
        self.assertIn("AutoReqProv: no", spec.splitlines(), "declared Requires are the only rpm dependencies")

    def test_hardware_vulkan_stays_optional(self):
        for family, accepted in {"deb": {"libvulkan1", "mesa-vulkan-drivers"}, "rpm": {"mesa-vulkan-drivers"}}.items():
            rendered = self.assemble.rendered_dependencies(ROOT, family)
            for package in accepted:
                self.assertEqual(satisfied(rendered["depends"], {package}), [])
                self.assertEqual(len(satisfied(rendered["recommends"], {package})), 1)


if __name__ == "__main__":
    unittest.main()
