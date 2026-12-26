{
  description = "PadStack Dev Proxmox container runtime dependencies";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
  };

  outputs = { self, nixpkgs }:
    let
      system = "x86_64-linux";
      pkgs = import nixpkgs { inherit system; };
    in {
      packages.${system} = {
        # Runtime used by LXC 100 (nginx + WireGuard tooling).
        infra-runtime = pkgs.buildEnv {
          name = "padstack-infra-runtime";
          paths = with pkgs; [
            nginx
            wireguard-tools
            iproute2
            openresolv
            procps
            bash
            coreutils
            gawk
            gnugrep
            findutils
          ];
          pathsToLink = [ "/bin" "/conf" "/share" "/etc" ];
        };

        default = self.packages.${system}.infra-runtime;
      };
    };
}
