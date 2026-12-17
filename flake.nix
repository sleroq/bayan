{
  description = "Bayan - Duplicate image and video detector bot";
  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
    flake-utils.url = "github:numtide/flake-utils";
  };

  outputs =
    {
      nixpkgs,
      flake-utils,
      ...
    }:
    flake-utils.lib.eachDefaultSystem (
      system:
      let
        pkgs = nixpkgs.legacyPackages.${system};
        go = pkgs.go_1_26;
        bayan = pkgs.buildGoModule {
          pname = "bayan";
          version = "0.1.0";
          src = ./.;
          vendorHash = "sha256-3RLr3mH9cc/nfgefoBhhk8EzvUq2GpqeWiSLRuWtsos=";
          subPackages = [ "cmd/bayan" ];
          ldflags = [
            "-s"
            "-w"
          ];
          buildInputs = with pkgs; [
            sqlite
            ffmpeg
            tesseract
          ];
          nativeBuildInputs = with pkgs; [
            pkg-config
            makeWrapper
          ];
          env.CGO_ENABLED = "1";
          modRoot = ".";
          postInstall = ''
            wrapProgram $out/bin/bayan --prefix PATH : ${
              pkgs.lib.makeBinPath [
                pkgs.ffmpeg
                pkgs.tesseract
              ]
            }
          '';
          meta = with pkgs.lib; {
            description = "Duplicate image and video detector bot for Telegram";
            homepage = "https://github.com/sleroq/bayan";
            license = licenses.gpl3Only;
            maintainers = [ ];
            platforms = platforms.linux ++ platforms.darwin;
          };
        };
      in
      {
        packages = {
          default = bayan;
          bayan = bayan;
        };
        devShells.default = pkgs.mkShell {
          buildInputs = with pkgs; [
            go
            gopls
            go-tools
            ffmpeg
            tesseract
            sqlite
            pkg-config
            air
            delve
          ];
          shellHook = ''
            echo "🤖 Bayan development environment"
            echo "Go version: $(go version)"
            echo "FFmpeg version: $(ffmpeg -version | head -1)"
            echo ""
            echo "Available commands:"
            echo "  go run ./cmd/bayan       - Run the bot directly"
            echo "  ./scripts/build.bash     - Build the project"
            echo "  ./scripts/run.bash       - Build and run with env vars"
            echo ""
            echo "Don't forget to:"
            echo "1. Copy scripts/env.bash.example to scripts/env.bash"
            echo "2. Fill in your environment variables"

            export CGO_ENABLED=1
          '';
          CGO_ENABLED = "1";
        };
        formatter = pkgs.nixpkgs-fmt;
      }
    );
}
