{
  bubblewrap,
  buildGoApplication,
  go,
  ...
}:
buildGoApplication {
  pname = "bubble";
  version = "unstable-2025-11-04";

  inherit go;
  modules = ./gomod2nix.toml;
  src = ./.;

  buildInputs = [bubblewrap];
}
