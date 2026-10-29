# Bubble

Command-line utility to wrap processes in a sandbox using [Bubblewrap](https://github.com/containers/bubblewrap).

## Usage

```bash
bubble [OPTIONS] -- PROGRAM [ARGS...]
```

### Default Behavior

**BLOCKED by default:**

- Network access (use `-n` to allow)
- Filesystem access except paths listed below
- Host PID namespace access (use `--host-pid` to allow)

**ALLOWED by default:**

- Current working directory (read-write)
- System paths like `/bin`, `/lib`, etc. (read-only)
- Nix paths: `/nix`, `$NIX_PROFILES` (read-only)
- HOME directory (use `-H` to isolate)
- All environment variables (use `-e` to whitelist specific variables)

### Options

```
-n                  Allow network access
-p                  Do not share current working directory
-H                  Use an isolated HOME
--id ID             Name isolated directories (default: PROGRAM)
--host-pid          Use the host PID namespace
-R, --xdg-runtime   Use a private XDG_RUNTIME_DIR
-r PATH             Mount PATH read-only (repeatable)
-w PATH             Mount PATH read-write (repeatable)
--device PATH       Mount a device at the same path (repeatable)
--args-file FILE    Load options from a JSON array (repeatable)
-e VAR              Whitelist environment variable VAR (repeatable, prepends `--clearenv`)
--dry-run           Print the bwrap command without executing it
-h, --help          Show help message
```

Any unrecognized option (before `--`) is passed directly to bwrap.

Argument files contain literal option tokens, for example:

```json
["--id", "tools", "-n", "-H", "-r", "../data", "--device", "/dev/kvm"]
```

### Examples

```bash
# Run a command with network access
bubble -n -- curl https://example.com

# Run with isolated HOME and read-only access to a directory
bubble -H -r /path/to/data -- my-program

# Run multiple commands with the same isolated HOME
bubble --id tools -H -- tool-a
bubble --id tools -H -- tool-b

# Run with access to host process IDs
bubble --host-pid -- ps -eo pid,comm

# Clear environment and whitelist specific environment variables
bubble -e HOME -e USER -e PATH -- my-program
```
