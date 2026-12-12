{ lib, stdenv, stdenvNoCC, fetchurl, autoPatchelfHook, unzip, python3, binutils
, glib, nss, nspr, at-spi2-core, dbus, libX11, libXcomposite, libXdamage
, libXext, libXfixes, libXrandr, libgbm, expat, libxcb, libxkbcommon, udev
, alsa-lib, fontconfig, source
}:
let
  pins = import ./resource-pins.nix { inherit lib source; system = stdenv.hostPlatform.system; };
  gitArchive = fetchurl {
    url = builtins.replaceStrings [ "{git_version}" "{build}" ] [ pins.git.git_version pins.git.build ] pins.git.url;
    sha256 = pins.git.sha256;
  };
  ocrArchive = fetchurl {
    url = "https://github.com/paintedwolf-ai/paintedwolf-tesseract/releases/download/v${pins.ocrVersion}/paintedwolf-tesseract-${pins.ocrVersion}-${pins.platform}.tar.gz";
    sha256 = pins.ocrSHA256;
  };
  scannerArchive = fetchurl {
    url = "https://github.com/paintedwolf-ai/paintedwolf-opengrep/releases/download/v${pins.scannerVersion}/opengrep-${pins.scannerVersion}-${pins.platform}.tar.gz";
    sha256 = pins.scannerSHA256;
  };
  headFiles = lib.mapAttrs (name: pin: fetchurl {
    url = "https://huggingface.co/${pins.decision.source.heads.repo}/resolve/${pins.decision.source.heads.revision}/${name}.safetensors";
    sha256 = pin.sha256;
  }) pins.decision.heads;
  modelFiles = lib.mapAttrs (path: sha256: fetchurl {
    url = "https://huggingface.co/${pins.model.id}/resolve/${pins.model.revision}/${path}";
    inherit sha256;
  }) pins.model.files;
  ocrDataFiles = lib.mapAttrs (language: sha256: fetchurl {
    url = "https://raw.githubusercontent.com/${pins.ocrData.repository}/${pins.ocrData.revision}/${language}.traineddata";
    inherit sha256;
  }) pins.ocrData.files;
in {
  inherit pins scannerArchive;
  browser = stdenv.mkDerivation {
    pname = "painted-wolf-code-browser";
    version = pins.browserVersion;
    src = fetchurl {
      url = "https://storage.googleapis.com/chrome-for-testing-public/${pins.browserVersion}/${pins.chromePlatform}/chrome-headless-shell-${pins.chromePlatform}.zip";
      sha256 = pins.browserSHA256;
    };
    nativeBuildInputs = [ unzip autoPatchelfHook ];
    buildInputs = [ glib nss nspr at-spi2-core dbus libX11 libXcomposite libXdamage
      libXext libXfixes libXrandr libgbm expat libxcb libxkbcommon udev alsa-lib
      fontconfig stdenv.cc.cc.lib ];
    dontConfigure = true;
    dontBuild = true;
    dontStrip = true;
    installPhase = ''
      runHook preInstall
      mkdir -p "$out"
      cp -r . "$out/browser"
      chmod -R u+w "$out/browser"
      chmod 0755 "$out/browser/chrome-headless-shell"
      addAutoPatchelfSearchPath "$out/browser"
      runHook postInstall
    '';
  };
  # The fetch script stages the pinned archive; its tools run only after
  # fixup patches them, so the install check reruns it on the staged tree.
  gitengine = stdenv.mkDerivation {
    pname = "painted-wolf-code-gitengine";
    version = "${pins.git.git_version}+${pins.git.build}";
    dontUnpack = true;
    nativeBuildInputs = [ autoPatchelfHook ];
    buildInputs = [ stdenv.cc.cc.lib ];
    dontConfigure = true;
    dontBuild = true;
    installPhase = ''
      runHook preInstall
      GITENGINE_DEST="$out/gitengine" GITENGINE_TARGET=${pins.target} \
        bash ${source}/scripts/gitengine-fetch.sh --archive ${gitArchive} --defer-run-checks
      runHook postInstall
    '';
    doInstallCheck = true;
    installCheckPhase = ''
      runHook preInstallCheck
      GITENGINE_DEST="$out/gitengine" GITENGINE_TARGET=${pins.target} bash ${source}/scripts/gitengine-fetch.sh
      runHook postInstallCheck
    '';
  };
  ocr = stdenvNoCC.mkDerivation {
    pname = "painted-wolf-code-ocr";
    version = pins.ocrVersion;
    dontUnpack = true;
    dontFixup = true;
    nativeBuildInputs = [ binutils ];
    installPhase = ''
      runHook preInstall
      mkdir trained-data
      ${lib.concatStringsSep "\n" (lib.mapAttrsToList (language: file: ''cp ${file} trained-data/${language}.traineddata'') ocrDataFiles)}
      OCRENGINE_DEST="$out/ocr" bash ${source}/scripts/ocrengine-fetch.sh \
        --target ${pins.target} --archive ${ocrArchive} --trained-data-dir "$PWD/trained-data"
      if readelf -l "$out/ocr/bin/tesseract" | grep -q INTERP; then
        echo "Refusing a nonstatic pinned OCR engine" >&2; exit 1
      fi
      runHook postInstall
    '';
  };
  decision = stdenvNoCC.mkDerivation {
    pname = "painted-wolf-code-decision-resources";
    version = pins.decision.release;
    dontUnpack = true;
    nativeBuildInputs = [ python3 ];
    installPhase = ''
      runHook preInstall
      mkdir heads
      ${lib.concatStringsSep "\n" (lib.mapAttrsToList (name: file: ''cp ${file} heads/${name}.safetensors'') headFiles)}
      python3 ${source}/scripts/stage-decide-heads.py \
        --manifest ${source}/lycaon/config/packs/painted-wolf/platform/host/decision-release.json \
        --source heads --destination "$out/decide/heads"
      model="$out/decide/models/${lib.replaceStrings [ "/" ] [ "--" ] pins.model.id}@${builtins.substring 0 12 pins.model.revision}"
      mkdir -p "$model"
      ${lib.concatStringsSep "\n" (lib.mapAttrsToList (path: file: ''install -Dm0644 ${file} "$model/${path}"'') modelFiles)}
      printf '%s\n' ${pins.model.revision} > "$model/.complete"
      runHook postInstall
    '';
  };
  scannerOriginal = stdenvNoCC.mkDerivation {
    pname = "painted-wolf-code-scanner-producer";
    version = pins.scannerVersion;
    dontUnpack = true;
    dontFixup = true;
    installPhase = ''
      mkdir -p "$out/artifact"
      cp ${scannerArchive} "$out/${pins.scannerSHA256}.tar.gz"
      tar -xzf "$out/${pins.scannerSHA256}.tar.gz" -C "$out/artifact"
    '';
  };
}
