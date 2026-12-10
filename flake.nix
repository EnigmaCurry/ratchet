{
  description = "ratchet - self-hosted multi-bot agent platform";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";

  outputs = { self, nixpkgs }:
    let
      systems = [
        "x86_64-linux"
        "aarch64-linux"
        "x86_64-darwin"
        "aarch64-darwin"
      ];
      forAllSystems = f:
        nixpkgs.lib.genAttrs systems (system: f nixpkgs.legacyPackages.${system});
    in
    {
      devShells = forAllSystems (pkgs:
        let
          goPkg = pkgs.go_1_26 or pkgs.go;
        in
        {
          default = pkgs.mkShell {
            packages = [
              goPkg
              pkgs.gopls
              pkgs.gotools
              pkgs.just
              pkgs.nodejs
              pkgs.sqlite
              pkgs.git
              pkgs.gh
              pkgs.jq
            ];

            # Always use the Nix-provided Go toolchain rather than downloading
            # unpatched prebuilt binaries on NixOS.
            GOTOOLCHAIN = "local";
          };
        });
    };
}
