let
  matrix = builtins.fromJSON (builtins.readFile ../linux/support-matrix.json);
in
map (architecture: architecture.nix_system) matrix.architectures
