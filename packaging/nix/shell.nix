{ lib, makeRustPlatform, callPackage, pkg-config, gtk3, glib, webkitgtk_4_1
, libsoup_3, openssl, source, frontend
}:
let
  tools = callPackage ./toolchains.nix { inherit source; };
  rust = makeRustPlatform { cargo = tools.rust; rustc = tools.rust; };
  sourcePath = /. + builtins.unsafeDiscardStringContext (toString source);
  componentSource = lib.fileset.toSource {
    root = sourcePath;
    fileset = lib.fileset.unions [
      (sourcePath + "/lycaon-den/src-tauri")
      (sourcePath + "/lycaon-den/shared")
      (sourcePath + "/VERSION")
      (sourcePath + "/lycaon/internal/backup/archive-limits.json")
      (sourcePath + "/lycaon/internal/editoroutbox/format.json")
      (sourcePath + "/lycaon/internal/presence/unlock-lifetime.json")
      (lib.fileset.maybeMissing (sourcePath + "/lycaon/internal/shellcontract/contract.json"))
      (sourcePath + "/packaging/update-limits.json")
      (sourcePath + "/packaging/linux/manifest/limits.json")
      (sourcePath + "/packaging/update-keys.json")
      (sourcePath + "/packaging/release-platforms.json")
    ];
  };
  package = rust.buildRustPackage {
    pname = "painted-wolf-code-shell";
    version = lib.strings.trim (builtins.readFile (source + "/VERSION"));
    src = componentSource;
    cargoLock.lockFileContents = builtins.readFile (source + "/lycaon-den/src-tauri/Cargo.lock");
    cargoRoot = "lycaon-den/src-tauri";
    buildAndTestSubdir = "lycaon-den/src-tauri";
    cargoBuildFlags = [ "--bin" "painted-wolf-code" ];
    # Plain Cargo builds do not receive the production feature from the Tauri CLI.
    # buildRustPackage derives cargoBuildFeatures from buildFeatures.
    buildFeatures = [ "tauri/custom-protocol" ];
    nativeBuildInputs = [ pkg-config ];
    buildInputs = [ gtk3 glib webkitgtk_4_1 libsoup_3 openssl ];
    env.PW_REQUIRE_RELEASE_PROTOCOL = "1";
    env.TAURI_CONFIG = builtins.toJSON {
      build.frontendDist = "${frontend}";
      bundle = {
        active = false;
        externalBin = [ ];
        resources = [ ];
        createUpdaterArtifacts = false;
      };
    };
    doCheck = false;
    meta = {
      description = "Native desktop ELF for the Painted Wolf Code Nix application";
      license = lib.licenses.asl20;
      platforms = import ./supported-systems.nix;
      mainProgram = "painted-wolf-code";
    };
  };
in
# The build script additionally refuses actual Tauri development metadata.
assert lib.assertMsg (package.cargoBuildFeatures == [ "tauri/custom-protocol" ])
  "The Nix desktop shell must build with the Tauri production protocol";
package
