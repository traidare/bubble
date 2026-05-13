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

**ALLOWED by default:**
- Current working directory (read-write)
- System paths like `/bin`, `/lib`, etc. (read-only)
- Nix paths: `/nix`, `$NIX_PROFILES` (read-only)
- HOME directory (use `-H` to isolate)
- All environment variables (use `-e` to whitelist specific variables)

### Options

```
-n              Allow network access
-p              Do not share current working directory
-H [PATH]       Use isolated HOME at PATH (default: ~/.var/app/internal.bubble.PROGRAM)
-r PATH         Mount PATH read-only (repeatable)
-w PATH         Mount PATH read-write (repeatable)
-e VAR          Whitelist environment variable VAR (repeatable, prepends `--clearenv`)
-v              Show debug information
-h, --help      Show help message
```

Any unrecognized option (before `--`) is passed directly to bwrap.

### Examples

```bash
# Run a command with network access
bubble -n -- curl https://example.com

# Run with isolated HOME and read-only access to a directory
bubble -H -r /path/to/data -- my-program

# Run multiple commands with the same isolated HOME
bubble -H ~/.var/app/internal.bubble.tools -- tool-a
bubble -H ~/.var/app/internal.bubble.tools -- tool-b

# Clear environment and whitelist specific environment variables
bubble -e HOME -e USER -e PATH -- my-program
```

## Credits

Inspired by [Nixwrap](https://github.com/rti/nixwrap)
