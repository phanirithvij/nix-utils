{
  description = "nix-utils";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
  };

  outputs =
    { self, nixpkgs }:
    let
      systems = [
        "x86_64-linux"
        "aarch64-linux"
        "aarch64-darwin"
      ];

      forEachSystem = nixpkgs.lib.genAttrs systems;
    in
    {
      packages = forEachSystem (
        system:
        let
          pkgs = nixpkgs.legacyPackages.${system};
        in
        {
          hydra-build-status = pkgs.buildGoModule {
            pname = "hydra-build-status";
            version = "0.3.0";
            src = ./.;
            subPackages = [ "cmd/hydra-build-status" ];
            vendorHash = "sha256-BX4Y6g51jPE7IbePSnqGUqhDQyFvGYhahMn95qpSOiQ=";
            env.CGO_ENABLED = 0;

            meta = {
              description = "Report Hydra build status across NixOS/Nixpkgs channels using store-paths.xz and cache pre-checks";
              homepage = "https://github.com/imincik/nix-utils";
              license = pkgs.lib.licenses.mit;
              mainProgram = "hydra-build-status";
            };
          };

          default = self.packages.${system}.hydra-build-status;

          package-versions = pkgs.python3Packages.buildPythonApplication {
            pname = "package-versions";
            version = "0-unstable";
            format = "other";

            src = ./.;

            dontBuild = true;
            dontUnpack = true;

            installPhase = ''
              runHook preInstall
              install -D ${./package-versions.py} $out/bin/package-versions
              runHook postInstall
            '';

            meta = {
              description = "Report packages versions and backport status";
              homepage = "https://github.com/imincik/nix-utils";
              license = pkgs.lib.licenses.mit;
              mainProgram = "package-versions";
            };
          };
        }
      );
    };
}
