{ lib, source, system }:
let
  fingerprints = {
    "lycaon/config/runtime/ocrengine/pin.yaml" = "ba93db87f0dd1e9203b6b7cdce87778eadffa8375392c45f0ad544133b06024b";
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
      ocrSHA256 = "5644e7edaaf23bb0dbca57e59a5888c9ed93668fc4e2793c2a5a14c5ce2d740e";
      scannerSHA256 = "3f475535a937edae0ad2429f3720af509c45365a7858925f04f6e92656bd5d61";
    };
    aarch64-linux = {
      platform = "linux-arm64";
      target = "aarch64-unknown-linux-gnu";
      chromePlatform = "linux-arm64";
      browserSHA256 = "efa5fb5763113b9ef27ca815ec53550e20626c033681a59a7f00bbbde7a59bcd";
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
  ocrVersion = "5.5.5+paintedwolf.1";
  ocrData = {
    repository = "tesseract-ocr/tessdata_fast";
    revision = "87416418657359cb625c412a48b6e1d6d41c29bd";
    files = {
      deu = "19d219bbb6672c869d20a9636c6816a81eb9a71796cb93ebe0cb1530e2cdb22d";
      fra = "ced037562e8c80c13122dece28dd477d399af80911a28791a66a63ac1e3445ca";
      spa = "6f2e04d02774a18f01bed44b1111f2cd7f3ba7ac9dc4373cd3f898a40ea6b464";
      rus = "e16e5e036cce1d9ec2b00063cf8b54472625b9e14d893a169e2b0dedeb4df225";
      ara = "e3206d3dc87fd50c24a0fb9f01838615911d25168f4e64415244b67d2bb3e729";
      chi_sim = "a5fcb6f0db1e1d6d8522f39db4e848f05984669172e584e8d76b6b3141e1f730";
      jpn = "1f5de9236d2e85f5fdf4b3c500f2d4926f8d9449f28f5394472d9e8d83b91b4d";
    };
  };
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
