{
  description = "torrentpick: pure-Go multi-torrent selective downloader with live TUI, background daemon, and AI-agent CLI";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
  };

  outputs = {
    self,
    nixpkgs,
  }: let
    supportedSystems = ["x86_64-linux" "aarch64-linux" "x86_64-darwin" "aarch64-darwin"];
    forEachSupportedSystem = f:
      nixpkgs.lib.genAttrs supportedSystems (system:
        f {
          pkgs = import nixpkgs {inherit system;};
          inherit system;
        });
    version = "0.3.2";
  in {
    devShells = forEachSupportedSystem ({pkgs, ...}: {
      default = pkgs.mkShell {
        packages = with pkgs; [
          go
          go-tools
          go-task
          git
        ];
        shellHook = ''
          if [ -d .git ] && [ -d .githooks ]; then
            git config core.hooksPath .githooks
          fi
        '';
      };
    });

    packages = forEachSupportedSystem ({pkgs, ...}: let
      torrentpick = pkgs.buildGoModule {
        pname = "torrentpick";
        inherit version;
        src = ./.;
        vendorHash = "sha256-x76uP3Elbnoz28pDo0j3S2y1EqV3i3Z0SlHkLoobrB8=";

        env = {
          CGO_ENABLED = "0";
        };

        subPackages = ["cmd/torrentpick"];

        ldflags = [
          "-s"
          "-w"
          "-X main.version=v${version}"
        ];

        # subPackages restricts buildGoModule's default checkPhase to cmd/torrentpick only;
        # run the full offline unit/TUI/localhost-swarm/E2E suite during nix build.
        checkPhase = ''
          runHook preCheck
          go test -count=1 ./cmd/... ./internal/...
          runHook postCheck
        '';

        meta = {
          description = "Pure-Go multi-torrent selective downloader with live TUI, daemon, and AI-agent CLI";
          homepage = "https://github.com/wjkoh/torrentpick";
          license = pkgs.lib.licenses.asl20;
          mainProgram = "torrentpick";
          platforms = supportedSystems;
        };
      };
    in {
      default = torrentpick;
      inherit torrentpick;
    });

    apps = forEachSupportedSystem ({system, ...}: {
      default = {
        type = "app";
        program = "${self.packages.${system}.default}/bin/torrentpick";
        meta = self.packages.${system}.default.meta;
      };
    });
  };
}
