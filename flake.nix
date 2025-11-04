{
  outputs = inputs:
    inputs.flake-parts.lib.mkFlake {inherit inputs;} ({...}: {
      systems = inputs.nixpkgs.lib.platforms.all;

      perSystem = {
        config,
        inputs',
        pkgs,
        ...
      }: {
        packages = {
          bubble = pkgs.callPackage ./. {
            inherit (inputs'.gomod2nix.legacyPackages) buildGoApplication;
          };
          default = config.packages.bubble;
        };

        devShells.default = pkgs.mkShell {
          packages = [
            (inputs'.gomod2nix.legacyPackages.mkGoEnv {
              pwd = ./.;
              go = pkgs.go;
            })
            inputs'.gomod2nix.legacyPackages.gomod2nix
          ];
        };
      };
    });

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
    flake-parts.url = "github:hercules-ci/flake-parts";

    gomod2nix = {
      url = "github:nix-community/gomod2nix";
      inputs.nixpkgs.follows = "nixpkgs";
    };
  };
}
