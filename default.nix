{
  bubblewrap,
  buildGoApplication,
  dtach,
  go,
  installShellFiles,
  lib,
  nftables,
  passt,
  tmux,
  ...
}:
buildGoApplication {
  pname = "bubble";
  version = "unstable-2026-12-03";
  meta.mainProgram = "bubble";

  inherit go;
  modules = ./gomod2nix.toml;
  src = ./.;

  ldflags = ["-X main.toolPath=${lib.makeBinPath [bubblewrap dtach nftables passt tmux]}"];

  nativeBuildInputs = [installShellFiles];

  postInstall = ''
    installShellCompletion --cmd bubble --fish completions/bubble.fish
  '';
}
