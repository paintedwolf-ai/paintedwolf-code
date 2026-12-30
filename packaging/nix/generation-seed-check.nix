{ lib, callPackage, source }:
let
  fixture = source + "/packaging/nix/fixtures/generation-seed";
  manifestData = builtins.fromJSON (builtins.readFile (fixture + "/manifest.json"));
  manifestWithName = name: builtins.toFile "manifest-bad-name.json" (builtins.toJSON (
    manifestData // {
      manifest = manifestData.manifest // {
        artifact = manifestData.manifest.artifact // { inherit name; };
      };
    }
  ));
  inputs = {
    inherit source;
    manifest = fixture + "/manifest.json";
    authority = fixture + "/authority.json";
    payloads."weights.fixture" = fixture + "/weights.fixture";
    license = lib.licenses.asl20;
  };
  seed = values: callPackage ./generation-seed.nix values;
  rejected = overrides: !(builtins.tryEval ((seed (inputs // overrides)).drvPath)).success;
in
assert rejected { payloads = { }; };
assert rejected {
  manifest = manifestWithName "../weights";
  payloads = { "../weights" = fixture + "/weights.fixture"; };
};
assert rejected { payloads = inputs.payloads // { "unlisted" = fixture + "/weights.fixture"; }; };
assert rejected {
  manifest = manifestWithName "manifest.json";
  payloads = { "manifest.json" = fixture + "/manifest.json"; };
};
seed inputs
