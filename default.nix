{
  bubblewrap,
  buildGoApplication,
  go,
  lib,
  makeWrapper,
  ...
}:
buildGoApplication {
  pname = "bubble";
  version = "unstable-2025-11-04";
  meta.mainProgram = "bubble";

  inherit go;
  modules = ./gomod2nix.toml;
  src = ./.;

  nativeBuildInputs = [makeWrapper];
  postInstall = ''
    wrapProgram "$out/bin/bubble" --prefix PATH : ${lib.makeBinPath [bubblewrap]}
  '';
}
