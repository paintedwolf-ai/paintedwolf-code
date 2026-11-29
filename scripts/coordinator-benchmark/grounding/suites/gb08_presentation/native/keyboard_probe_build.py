"""Stage a signed keyboard probe for review without installing it."""
from pathlib import Path
import hashlib
import plistlib
import subprocess


def build_probe(stage: Path) -> Path:
    bundle = stage / "Grounding Keyboard Probe.app"
    macos = bundle / "Contents" / "MacOS"
    macos.mkdir(parents=True)
    binary = macos / "GroundingKeyboardProbe"
    source = Path(__file__).with_name("KeyboardProbe.swift")
    subprocess.run(
        ["xcrun", "swiftc", "-parse-as-library", "-target", "arm64-apple-macos15",
         "-O", str(source), "-o", str(binary)],
        check=True,
    )
    info = bundle / "Contents" / "Info.plist"
    with info.open("wb") as stream:
        plistlib.dump({
            "CFBundleExecutable": binary.name,
            "CFBundleIdentifier": "dev.paintedwolf.grounding-keyboard-probe",
            "CFBundleName": "Grounding Keyboard Probe",
            "CFBundleDisplayName": "Grounding Keyboard Probe",
            "CFBundlePackageType": "APPL",
            "CFBundleVersion": "2",
            "CFBundleShortVersionString": "1.1",
            "LSMinimumSystemVersion": "15.0",
            "LSUIElement": True,
        }, stream)
    subprocess.run(["/usr/bin/plutil", "-lint", str(info)], check=True)
    subprocess.run(["/usr/bin/codesign", "--force", "--sign", "-", str(bundle)], check=True)
    subprocess.run(["/usr/bin/codesign", "--verify", "--strict", str(bundle)], check=True)
    manifest = stage / "probe-SHA256SUMS"
    relative_binary = binary.relative_to(stage)
    manifest.write_text(
        f"{hashlib.sha256(binary.read_bytes()).hexdigest()}  {relative_binary}\n", encoding="utf-8"
    )
    return binary
