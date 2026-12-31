{
  description = "PadStack Dev Pi agent runtime";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
    # Pi 1.12.0, pinned by commit so sessions never invoke an @latest download.
    pi.url = "github:earendil-works/pi/145f6b3a1f9239e82e587ad60a17290227ae1b55";
    pi.inputs.nixpkgs.follows = "nixpkgs";
  };

  outputs = { self, nixpkgs, pi }:
    let
      system = "x86_64-linux";
      pkgs = import nixpkgs { inherit system; };
    in {
      packages.${system} = {
        pi-runtime = pkgs.buildEnv {
          name = "padstack-pi-runtime";
          paths = with pkgs; [
            pi.packages.${system}.default
            nodejs_22
            pnpm
            git
            bash
            bubblewrap
            coreutils
            curl
            cacert
            diffutils
            fd
            findutils
            gawk
            gnugrep
            gnused
            gnutar
            gzip
            procps
            ripgrep
          ];
          pathsToLink = [ "/bin" "/share" "/etc" ];
        };

        default = self.packages.${system}.pi-runtime;
      };
    };
}
