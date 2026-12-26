{ lib, makeRustPlatform, callPackage, pkg-config, glib, dbus, source }:
let
  tools = callPackage ./toolchains.nix { inherit source; };
  rust = makeRustPlatform { cargo = tools.rust; rustc = tools.rust; };
  sourcePath = /. + builtins.unsafeDiscardStringContext (toString source);
in rust.buildRustPackage {
  pname = "painted-wolf-code-desktop-settings";
  version = lib.strings.trim (builtins.readFile (source + "/VERSION"));
  src = lib.fileset.toSource {
    root = sourcePath;
    # The manifest reader compiles in its limits, and its tests open the shared corpus.
    fileset = lib.fileset.unions [
      (sourcePath + "/lycaon-den/src-tauri")
      (sourcePath + "/packaging/linux/manifest/testdata")
      (sourcePath + "/packaging/linux/manifest/limits.json")
    ];
  };
  cargoLock.lockFileContents = builtins.readFile (source + "/lycaon-den/src-tauri/Cargo.lock");
  cargoRoot = "lycaon-den/src-tauri";
  buildAndTestSubdir = "lycaon-den/src-tauri";
  cargoBuildFlags = [ "--package" "desktop-settings-observer" "--bin" "pw-desktop-settings" ];
  cargoTestFlags = [ "--package" "desktop-settings-observer" ];
  nativeBuildInputs = [ pkg-config ];
  nativeCheckInputs = [ dbus ];
  buildInputs = [ glib ];
  meta = {
    description = "Read-only desktop preferences observer for Painted Wolf Code";
    license = lib.licenses.asl20;
    platforms = import ./supported-systems.nix;
    mainProgram = "pw-desktop-settings";
  };
}
