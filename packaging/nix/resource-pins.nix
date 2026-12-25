{ lib, source, system }:
let
  fingerprints = {
    # PENDING v5.5.5+paintedwolf.2 release.json: refresh after updating pin.yaml.
    "lycaon/config/runtime/ocrengine/pin.yaml" = "6d29376b29c12dfb580c83b12922c9ff87a143a40d1f175be76916246865161a";
    "lycaon/internal/browserengine/chrome_pin.go" = "051dcbd662384c9ba772a5331ef48574528ab6197f6c49139cefce56aae3c072";
    "lycaon/internal/decide/bialy/models.go" = "e1d59b931389b1b8edd1dd54a497eb9fde89476ca62742e8087d7a9e1d0d59b9";
    "lycaon/config/runtime/scanners/bundled-manifest.yaml" = "df0565f03d60c4aaffaef3f8647da63293fe683c7cc1792d7e1f5ad71c6e19b9";
  };
  platforms = {
    x86_64-linux = {
      platform = "linux-amd64";
      target = "x86_64-unknown-linux-gnu";
      chromePlatform = "linux64";
      browserSHA256 = "a471489f6d63a8bf235009d2a74f4465e9adff3c79eb8620602775a284b999af";
      # PENDING v5.5.5+paintedwolf.2 release.json: replace ocrSHA256 below.
      ocrSHA256 = "5644e7edaaf23bb0dbca57e59a5888c9ed93668fc4e2793c2a5a14c5ce2d740e";
      scannerSHA256 = "3f475535a937edae0ad2429f3720af509c45365a7858925f04f6e92656bd5d61";
    };
    aarch64-linux = {
      platform = "linux-arm64";
      target = "aarch64-unknown-linux-gnu";
      chromePlatform = "linux-arm64";
      browserSHA256 = "efa5fb5763113b9ef27ca815ec53550e20626c033681a59a7f00bbbde7a59bcd";
      # PENDING v5.5.5+paintedwolf.2 release.json: replace ocrSHA256 below.
      ocrSHA256 = "735879c7e6d139f6ef40e36b28a132595b51dd7432d688a5790ce6cc52bcf61c";
      scannerSHA256 = "c10664d83045aecded510387fff078ceb53d3ff2f56f53f24e42ba3a74080d2a";
    };
  };
  # The Git pin is flat within each platform, the schema
  # scripts/gitengine-fetch.sh reads; a platform's keys override the top level.
  gitPin = key:
    let
      lines = lib.splitString "\n" (builtins.readFile (source + "/lycaon/config/gitengine/pin.yaml"));
      field = indent: builtins.match "${indent}([a-z0-9_]+): \"([^\"]*)\"";
      read = acc: line:
        let
          section = builtins.match "  ([a-z0-9-]+):" line;
          top = field "" line;
          entry = field "    " line;
          set = attrs: match: attrs // { ${builtins.elemAt match 0} = builtins.elemAt match 1; };
        in
        if section != null then acc // { section = builtins.head section; }
        else if top != null then acc // { top = set acc.top top; }
        else if entry != null && acc.section != null then acc // {
          platforms = acc.platforms // { ${acc.section} = set (acc.platforms.${acc.section} or { }) entry; };
        }
        else acc;
      parsed = lib.foldl' read { section = null; top = { }; platforms = { }; } lines;
    in
    parsed.top // parsed.platforms.${key};
in
assert lib.assertMsg (lib.all (path:
  builtins.hashFile "sha256" (source + "/${path}") == fingerprints.${path}
) (builtins.attrNames fingerprints))
  "Review and update the Nix resource pins together with the runtime catalogs";
platforms.${system} // {
  git = gitPin platforms.${system}.platform;
  browserVersion = "158.0.8127.107";
  ocrVersion = "5.5.5+paintedwolf.2";
  scannerVersion = "1.30.0+paintedwolf.40";
  model = {
    id = "convaiinnovations/laya-multilingual";
    revision = "e4e9ddf21a7b1903b7acffd8814ad4307bf63a67";
    files = {
      "rl_agent_config.json" = "25061739243b617ad88d1219ba6f8a9c86c5881ca28df024fa2d9b3b2fcc30c6";
      "model.safetensors" = "9d628fd971b700382ac6f65920a86f149777b2e748e0c955fb3b19695aa8f204";
      "encoder/config.json" = "83f6916d13ef0f556ac461f28308dc2bffa7ebeadee8ec9e2db5812020ea5bb4";
      "tokenizer/tokenizer.json" = "609d8f4c067cd3950f88594c5a802616cea245823836ef5848ee4fc40aab5b6f";
      "tokenizer/tokenizer_config.json" = "424b69444bf7b5809dc2cd2e36d0bd71b8055124dd24274d6db3c655d38205e7";
    };
  };
  decision = lib.importJSON (source + "/lycaon/config/packs/painted-wolf/platform/host/decision-release.json");
}
