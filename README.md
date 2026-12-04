# bubble

bubble runs commands, such as coding agents, in a
[Bubblewrap](https://github.com/containers/bubblewrap) sandbox.

bubble needs Linux with unprivileged user namespaces and a runtime directory
that only you can access (`$XDG_RUNTIME_DIR`, or else `/run/user/UID`). The Nix
package (`nix build`) embeds the paths of `bwrap`, `pasta` (passt), `nft`
(nftables), `dtach` and `tmux`, and installs a fish completion. Other builds
look for them in `PATH`, so install the ones your launches use. bubble skips any
that a process of yours could change, such as those in your home.

## Usage

```sh
bubble --session -- claude        # start a session in the project
bubble -w ../lib -- codex         # also mount a sibling repo writable
bubble --host-port 5432 -- bash   # reach a database on the host's loopback
bubble --net none -- make test    # without network
bubble --dry-run -- claude        # print the pasta, nft and bwrap commands
```

`bubble --help` lists the options and which of them [grants](#grants) may
contain.

## What the sandbox sees

- System files are read-only: `/bin`, `/usr/bin`, `/lib*`, `/usr/lib*`, `/nix`,
  the `NIX_PROFILES`, and the files under `/etc` for Nix, users, hosts, the time
  zone, fonts and certificates. `/dev`, `/proc` and `/tmp` are new, and
  `/var/run` links to `/run`.
- The configured `home` is writable at `$HOME`, and each launch gets an empty
  `/run/user/UID` of its own.
- The project is writable: the nearest directory at or above the working
  directory that contains `.git`, short of `$HOME`, or else the working
  directory itself. The command starts in the working directory. bubble refuses
  to share `$HOME` or a directory above it; there, use `--no-cwd`, which skips
  the project and starts the command in `$HOME`.
- Further mounts come from the configuration, the profile, the grants and the
  command line. bubble hands bwrap their opened sources, so the sandbox can't
  swap a source after bubble has checked it. If a target leads through a symlink
  that the sandbox already shows, such as one in the project, the mount goes
  where the symlink leads. bubble refuses a mount that would hide that symlink
  or another mount. No writable mount may overlap the grant store,
  `$XDG_RUNTIME_DIR/bubble` or `BUBBLE_CONFIG`.
- Processes run in new PID, IPC, UTS, cgroup and user namespaces, and the
  sandbox ends with its first process. bwrap's `--new-session` keeps the sandbox
  from typing into your terminal, but it also takes job control from a shell
  that runs directly; start a shell with `--session` instead. bubble refuses to
  run inside a sandbox, which a read-only `/run/bubble` marks.
- The environment starts empty and gets the host's current values of the
  variables that `env.allow` or `--env` names and of those that direnv set, as
  `DIRENV_DIFF` lists them. A trailing `*` in `env.allow` matches a prefix, as
  in `LC_*`. Then `env.set`, the profile's `env` and bubble's own `HOME`,
  `XDG_RUNTIME_DIR`, `BUBBLE_ID`, `BUBBLE_SESSION` and, with a profile,
  `BUBBLE_PROFILE` apply in that order, overriding earlier values. bwrap itself
  starts with an empty environment and sets the sandbox's from its arguments, so
  variables such as `LD_PRELOAD` can't act on bwrap before it confines anything.

## Configuration

`BUBBLE_CONFIG` names the JSON configuration file; without one, the defaults
apply. Paths are absolute, and unknown fields are errors.

```json
{
  "id": "agents",
  "env": {
    "allow": ["PATH", "TERM", "LANG", "LC_*"],
    "set": { "EDITOR": "nvim" }
  },
  "mounts": [{ "source": "/home/me/Projects", "mode": "ro" }],
  "profiles": {
    "work": { "env": { "CLAUDE_CONFIG_DIR": "/home/me/.claude-work" } }
  },
  "network": { "allow": ["192.168.1.50/32"] }
}
```

| Field                | Default                         | Meaning                                       |
| -------------------- | ------------------------------- | --------------------------------------------- |
| `id`                 | `bubble`                        | names `$XDG_RUNTIME_DIR/bubble/ID` and `home` |
| `home`               | `~/.var/app/internal.bubble.ID` | the sandbox's `$HOME`, created if missing     |
| `env.allow`          | `PATH`, `TERM`, `LC_*`, …       | the host's variables to pass                  |
| `env.set`            |                                 | variables to set                              |
| `mounts`             |                                 | paths to mount, see below                     |
| `profiles`           |                                 | sets of `mounts` and `env` for `--profile`    |
| `defaultProfile`     |                                 | the profile without `--profile`               |
| `network.mode`       | `internet`                      | the default for `--net`                       |
| `network.allow`      |                                 | `--allow-net` for every launch                |
| `network.hostPorts`  |                                 | `--host-port` for every launch                |
| `session.defaultFor` |                                 | the programs that get a session by default    |
| `session.tmux`       | the package's, or from `PATH`   | the tmux of sessions                          |

A mount has a `source`, a `target` that defaults to `source`, and a `mode` of
`ro`, `rw` or `dev`. With `resolveTarget`, it mounts over the file that `target`
resolves to, such as a program that a profile replaces.

## Grants

Grants are a project's launch options. They live on the host, in the grant store
under `$XDG_CONFIG_HOME/bubble` (by default `~/.config/bubble`), so neither the
sandbox nor a repository that you clone can grant anything. `bubble grants`
edits the current project's grants in `$VISUAL` or `$EDITOR`, which bubble looks
up in `PATH` as it does its tools, unless the variable gives a path:

```
# One launch option per line
-w ../nix-common
-r /var/lib/data
--kvm
--allow-net 192.168.1.50/32
--host-port 8384
--profile work
```

- Lines that start with `#` are comments. The rest of an option's line is its
  value, so paths may contain spaces. Relative paths resolve from the directory
  that the grants belong to. bubble refuses a path that leads through a symlink,
  which the sandbox might redirect.
- The editor works on a copy, which replaces the grants once the editor exits
  successfully. bubble then checks them with each profile, and launches refuse
  grants with errors.
- A launch uses the grants of the working directory or of its nearest ancestor
  that has some, going by the path you entered: through a symlink, the grants of
  the symlink's path apply, not those of the directory it leads to. A project
  inside another, such as a submodule, uses the outer project's grants until you
  save grants of its own.
- Options on the command line add to the grants, except `--net` and `--profile`,
  which replace those of the grants.

## Network

With `--net internet`, the default, the sandbox gets a network namespace of its
own, which [pasta](https://passt.top/) connects to the internet over IPv4. DNS
goes through pasta to the host's first IPv4 nameserver.

- Rules in that namespace, which the sandbox can't change, reject connections at
  once to the non-global IPv4 ranges (loopback, private, shared, link-local,
  documentation and multicast) and to the subnets of the host's interfaces at
  launch. That puts the host's services, the LAN and cloud metadata out of
  reach, and the separate namespace hides the host's abstract Unix sockets, such
  as X11's. Global addresses stay reachable, including those that the host
  routes through a VPN or that an interface gets after launch. IPv6 is off.
- `--allow-net CIDR` and `network.allow` make exceptions, e.g. for a LAN host or
  the host's own LAN address.
- `--host-port PORT` forwards TCP connections to that port on the sandbox's
  loopback to the same port on the host's loopback.
- If pasta or the rules fail, nothing starts. As root, pasta would switch to
  `nobody`, so `--net internet` refuses to run; use `--net host` there.

`--net host` shares the host's network, unrestricted. `--net none` leaves only
loopback.

## Sessions

A session runs the command in tmux inside the sandbox, and the launch attaches
to it. Ctrl-\ or tmux's prefix+d detaches, and the command keeps running, also
after its terminal closes. `bubble ls` lists the sandboxes, `bubble attach [ID]`
attaches again, and `bubble stop ID` ends a session or a direct launch.

- Outside tmux, a launch from a terminal gets a session when it runs a program
  from `session.defaultFor`, whatever its arguments. `--session` forces a
  session, which starts in the background without a terminal, and
  `--no-session` runs the command directly. One-shot commands such as
  `claude -p` need `--no-session`, since their output disappears when the
  session ends.
- Inside tmux, only hcom gets a session this way, so that it can open its
  agents' panes in the session's tmux. Each session has its own PIDs and
  network, so tools that coordinate agents by PID or over loopback, such as
  hcom, have to stay within one session. For hcom's dashboard, open another
  window in the session with prefix+c and run `hcom` there.
- A tmux server can make its clients run commands and open files, so the tmux
  client runs inside the sandbox too. The host attaches with dtach, which only
  relays bytes.
- Ctrl-Z reaches the agent. A pane whose command fails stays open so that you
  can read the error; close it with prefix+x. A launch that stays attached until
  the session ends exits with the command's status. tmux keeps the terminal
  type of the launch, or xterm-256color without one, also when you attach later
  from another terminal.

## Docker

`--docker` mounts the host's Docker socket at `/run/docker.sock`, following the
host's `/run/docker.sock` if it's a symlink, e.g. to a rootless daemon. The
daemon runs outside the sandbox, so its containers can mount whatever the daemon
can read and use the host's network.

## Trust model

- Launches with the same configuration share `home`, so agent configuration,
  hooks and skills that one sandbox writes reach the others. Host tools that
  read `home`, e.g. through a link into it, read what a sandbox wrote.
- Review code that agents write before it runs on the host: a repo's Git hooks
  and config (e.g. `core.fsmonitor` or `core.hooksPath`), hook frameworks such
  as pre-commit, tests, build scripts, programs that direnv adds to `PATH` and
  files that direnv evaluates. nix-direnv's `nix_direnv_manual_reload` lets you
  review changes before direnv reloads.
- The Nix daemon builds outside the sandbox. Fixed-output builds can reach the
  host's network, including the LAN, and their logs come back.
- Agent output reaches your terminal, escape sequences included.
