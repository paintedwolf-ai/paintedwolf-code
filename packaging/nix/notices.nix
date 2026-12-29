{ lib, stdenvNoCC, callPackage, makeRustPlatform, buildGoModule, go-licenses
, source, frontend
, inputs ? callPackage ./resource-inputs.nix { inherit source; }
}:
let
  tools = callPackage ./toolchains.nix { inherit source; };
  rust = makeRustPlatform { cargo = tools.rust; rustc = tools.rust; };
  cargoAbout = callPackage ./notice-tools.nix { inherit source; };
  goLicenses = go-licenses.override {
    go = tools.go;
    buildGoModule = buildGoModule.override { go = tools.go; };
  };
  engine = callPackage ./engine.nix { inherit source; };
  goPackages = map (pkg: "./${pkg}") (import ./engine-packages.nix);
  goInventory = engine.overrideAttrs (old: {
    pname = "painted-wolf-code-go-notices";
    nativeBuildInputs = old.nativeBuildInputs ++ [ goLicenses ];
    preBuild = "";
    buildPhase = ''
      runHook preBuild
      # go-licenses resolves local replacement roots from go.mod, while the
      # offline build resolves packages from vendor. Keep both attributions on
      # the same reviewed vendored copy for this inventory only.
      while read -r module root; do
        substituteInPlace go.mod vendor/modules.txt --replace-fail "=> $root" "=> ./vendor/$module"
      done < <(sed -n 's|^replace \([^ ]*\) => \(\.\./third_party/[^ ]*\)$|\1 \2|p' go.mod)
      packages=(${lib.escapeShellArgs goPackages})
      ignored=(--ignore=github.com/lycaon/lycaon --ignore=github.com/deitch/magic
        --ignore=github.com/alecthomas/chroma/v2)
      go-licenses check "''${packages[@]}" "''${ignored[@]}" \
        --ignore=github.com/spdx/tools-golang --disallowed_types=forbidden,restricted,unknown
      go-licenses csv "''${packages[@]}" --ignore=github.com/lycaon/lycaon > go.csv
      go-licenses save "''${packages[@]}" "''${ignored[@]}" --save_path=go-save --force
      runHook postBuild
    '';
    installPhase = ''
      mkdir -p "$out"
      cp go.csv "$out/"
      cp -R go-save "$out/"
    '';
    postInstall = "";
  });
  npmInventory = frontend.overrideAttrs (_: {
    pname = "painted-wolf-code-npm-notices";
    buildPhase = ''
      mkdir -p scripts
      cp ${source}/scripts/licenses-npm-notices.ts scripts/licenses-npm-notices.ts
      bun scripts/licenses-npm-notices.ts --out npm.md
    '';
    installPhase = ''mkdir -p "$out"; cp npm.md "$out/"'';
    dontFixup = true;
  });
  cratePaths = {
    crates = "lycaon-den/src-tauri";
    document-crates = "lycaon/internal/documentcore/native";
    decide-crates = "lycaon/internal/decide/native";
    generation-crates = "lycaon/internal/generation/native";
  };
  crateVendors = lib.mapAttrs (_: path: rust.importCargoLock {
    lockFile = source + "/${path}/Cargo.lock";
  }) cratePaths;
  rustInventory = stdenvNoCC.mkDerivation {
    pname = "painted-wolf-code-rust-notices";
    version = lib.strings.trim (builtins.readFile (source + "/VERSION"));
    src = source;
    nativeBuildInputs = [ tools.rust cargoAbout ];
    env.CARGO_NET_OFFLINE = "true";
    dontConfigure = true;
    dontBuild = true;
    installPhase = ''
      mkdir -p "$out"
      export CARGO_HOME="$TMPDIR/cargo-home"
      mkdir -p "$CARGO_HOME"
      ${lib.concatStringsSep "\n" (lib.mapAttrsToList (name: path: let
        manifest = builtins.fromTOML (builtins.readFile (source + "/${path}/Cargo.toml"));
        features = manifest.package.metadata.notices.features or [];
      in ''
        mkdir -p ${path}/.cargo
        cat > ${path}/.cargo/config.toml <<'CARGO_CONFIG'
        [source.crates-io]
        replace-with = "vendored-sources"
        [source.vendored-sources]
        directory = "${crateVendors.${name}}"
        CARGO_CONFIG
        (
          cd ${path}
          cargo-about generate --frozen --fail --format json \
            --config ${source}/lycaon-den/src-tauri/about.toml \
            ${lib.optionalString (features != []) "--features ${lib.escapeShellArg (lib.concatStringsSep "," features)}"} \
            -o "$out/${name}.json"
        )
      '') cratePaths)}
    '';
  };
in stdenvNoCC.mkDerivation {
  pname = "painted-wolf-code-third-party-notices";
  version = lib.strings.trim (builtins.readFile (source + "/VERSION"));
  src = source;
  nativeBuildInputs = [ tools.bun ];
  env.SOURCE_DATE_EPOCH = toString (source.lastModified or 1);
  dontConfigure = true;
  dontBuild = true;
  postPatch = ''
    substituteInPlace scripts/licenses-assemble.ts \
      --replace-fail 'new Date().toISOString()' 'new Date(Number(process.env.SOURCE_DATE_EPOCH) * 1000).toISOString()'
  '';
  installPhase = ''
    mkdir -p "$out"
    bun scripts/licenses-assemble.ts \
      --go-csv ${goInventory}/go.csv --go-save ${goInventory}/go-save \
      --npm-md ${npmInventory}/npm.md \
      --crates-json ${rustInventory}/crates.json \
      --document-crates-json ${rustInventory}/document-crates.json \
      --decide-crates-json ${rustInventory}/decide-crates.json \
      --generation-crates-json ${rustInventory}/generation-crates.json \
      --opengrep-artifact ${inputs.scannerOriginal}/artifact \
      --out "$out/THIRD-PARTY-NOTICES.md"
  '';
  passthru = { inherit goInventory npmInventory rustInventory cargoAbout; };
  meta = {
    description = "Offline complete third-party notices for Painted Wolf Code";
    license = lib.licenses.asl20;
    platforms = import ./supported-systems.nix;
  };
}
