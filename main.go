package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

const usage = `Usage: bubble [OPTIONS] -- PROGRAM [ARGS...]

Options:
-n              Allow network access
-p              Do not share current working directory
-H [PATH]       Use isolated HOME at PATH (default: ~/.var/app/internal.bubble.PROGRAM)
-r PATH         Mount PATH read-only (repeatable)
-w PATH         Mount PATH read-write (repeatable)
-e VAR          Set environment variable VAR from current environment (repeatable)
-v              Show debug information
-h, --help      Show this help message

Any other option (before --) is directly passed to bwrap.
`

var (
	baseArgs = []string{
		"--unshare-all", "--die-with-parent", "--new-session",
		"--dev", "/dev",
		"--proc", "/proc",
		"--tmpfs", "/tmp",
	}

	systemPaths = []string{
		"/bin", "/usr/bin",
		"/lib", "/lib64", "/usr/lib", "/usr/lib64",
		"/etc/group", "/etc/passwd", "/etc/fonts",
		"/nix", "/etc/nix", "/etc/static/nix",
	}

	networkPaths = []string{
		"/etc/ca-certificates",
		"/etc/resolv.conf",
		"/etc/ssl",
		"/etc/static/ssl",
	}
)

type Config struct {
	command          []string
	shareCwd         bool
	verbose          bool
	isolatedHome     bool
	isolatedHomePath string
	enableNetwork    bool
	whitelistEnv     bool
	extraOptions     []ExtraOption
}

func main() {
	if _, err := exec.LookPath("bwrap"); err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		os.Exit(1)
	}

	config := &Config{shareCwd: true}
	if err := config.parseArgs(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		if errors.Is(err, ErrMissingCommand) {
			fmt.Fprint(os.Stderr, usage)
		}
		os.Exit(1)
	}

	if err := config.Run(); err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		os.Exit(1)
	}
}

func (c *Config) Run() error {
	bwrapArgs := append([]string{}, baseArgs...)

	for _, path := range systemPaths {
		if _, err := os.Stat(path); err == nil {
			bwrapArgs = append(bwrapArgs, "--ro-bind", path, path)
		}
	}

	if profilePaths := os.Getenv("NIX_PROFILES"); profilePaths != "" {
		for path := range strings.FieldsSeq(profilePaths) {
			if _, err := os.Stat(path); err == nil {
				bwrapArgs = append(bwrapArgs, "--ro-bind", path, path)
			}
		}
	}

	homeDir := os.Getenv("HOME")
	if c.isolatedHome {
		isolatedPath, err := isolatedHomePath(homeDir, c.command[0], c.isolatedHomePath)
		if err != nil {
			return fmt.Errorf("failed to resolve isolated home: %w", err)
		}
		if err := os.MkdirAll(isolatedPath, 0o755); err != nil {
			return fmt.Errorf("failed to create isolated home: %w", err)
		}
		bwrapArgs = append(bwrapArgs, "--bind", isolatedPath, homeDir)
	}

	if c.enableNetwork {
		bwrapArgs = append(bwrapArgs, "--share-net")
		for _, path := range networkPaths {
			if _, err := os.Stat(path); err == nil {
				bwrapArgs = append(bwrapArgs, "--ro-bind", path, path)
			}
		}
	}

	if c.whitelistEnv {
		bwrapArgs = append(bwrapArgs, "--clearenv")
	}

	// Process extra options in the order they were given
	for _, opt := range c.extraOptions {
		opt.apply(&bwrapArgs)
	}

	if c.shareCwd {
		cwd, err := os.Getwd()
		if err != nil {
			return fmt.Errorf("could not get CWD: %w", err)
		}

		if c.isolatedHome && cwd == homeDir {
			fmt.Fprintf(os.Stderr, "Not sharing CWD %q, since `isolatedHome` was enabled...\n", homeDir)
		} else {
			cwdArgs, err := cwdBindArgs(cwd)
			if err != nil {
				return fmt.Errorf("could not bind CWD: %w", err)
			}
			bwrapArgs = append(bwrapArgs, cwdArgs...)
		}
	}

	// Add command to sandbox
	args := append(bwrapArgs, c.command...)

	cmd := exec.Command("bwrap", args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr

	if c.verbose {
		fmt.Fprintf(os.Stderr, "[sandbox] bwrap %s\n", strings.Join(args, " "))
	}

	if err := cmd.Run(); err != nil {
		return err
	}
	return nil
}

var ErrMissingCommand = errors.New("no command specified")

func (c *Config) parseArgs(args []string) error {
	popArg := func(args *[]string) string {
		val := (*args)[0]
		*args = (*args)[1:]
		return val
	}

	for len(args) > 0 {
		arg := args[0]
		args = args[1:]

		switch arg {
		case "--":
			c.command = args
			return nil
		case "-h", "--help":
			fmt.Print(usage)
			os.Exit(0)
		case "-v":
			c.verbose = true
		case "-n":
			c.enableNetwork = true
		case "-p":
			c.shareCwd = false
		case "-H":
			c.isolatedHome = true
			if shouldConsumeHomePath(args) {
				c.isolatedHomePath = popArg(&args)
			}
		case "-r":
			path := popArg(&args)
			if err := validatePath(path); err != nil {
				return err
			}
			c.extraOptions = append(c.extraOptions, pathROOption{path})
		case "-w":
			path := popArg(&args)
			if err := validatePath(path); err != nil {
				return err
			}
			c.extraOptions = append(c.extraOptions, pathRWOption{path})
		case "-e":
			envVar := popArg(&args)
			c.extraOptions = append(c.extraOptions, envOption{envVar})
			c.whitelistEnv = true
		default:
			if strings.HasPrefix(arg, "-") {
				var bwrapValues []string

				// Consume all following non-flag arguments as values for this flag
				for len(args) > 0 && !strings.HasPrefix(args[0], "-") && args[0] != "--" {
					bwrapValues = append(bwrapValues, args[0])
					args = args[1:]
				}

				c.extraOptions = append(c.extraOptions, bwrapArgOption{flag: arg, values: bwrapValues})
			} else {
				c.command = append([]string{arg}, args...)
				return nil
			}
		}
	}

	return ErrMissingCommand
}

func shouldConsumeHomePath(args []string) bool {
	if len(args) == 0 || args[0] == "--" || strings.HasPrefix(args[0], "-") {
		return false
	}
	return isPathArgument(args[0]) || slices.Contains(args[1:], "--")
}

func isPathArgument(arg string) bool {
	return arg == "." ||
		arg == ".." ||
		strings.HasPrefix(arg, "/") ||
		strings.HasPrefix(arg, "./") ||
		strings.HasPrefix(arg, "../") ||
		strings.HasPrefix(arg, "~/") ||
		strings.Contains(arg, string(filepath.Separator))
}

func isolatedHomePath(homeDir, commandPath, customPath string) (string, error) {
	if customPath == "" {
		return filepath.Join(homeDir, ".var", "app", "internal.bubble."+filepath.Base(commandPath)), nil
	}
	return filepath.Abs(expandHomePath(customPath, homeDir))
}

func expandHomePath(path, homeDir string) string {
	if path == "~" {
		return homeDir
	}
	if after, ok := strings.CutPrefix(path, "~/"); ok {
		return filepath.Join(homeDir, after)
	}
	return path
}

func validatePath(path string) error {
	resolved, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	if _, err := os.Stat(resolved); err != nil {
		return err
	}
	return nil
}

type ExtraOption interface {
	apply(args *[]string)
}

type (
	pathROOption   struct{ path string }
	pathRWOption   struct{ path string }
	envOption      struct{ varName string }
	bwrapArgOption struct {
		flag   string
		values []string
	}
)

func (o pathROOption) apply(args *[]string) {
	if optArgs, err := mirrorHostPath(o.path, "--ro-bind"); err == nil {
		*args = append(*args, optArgs...)
	}
}

func (o pathRWOption) apply(args *[]string) {
	if optArgs, err := mirrorHostPath(o.path, "--bind"); err == nil {
		*args = append(*args, optArgs...)
	}
}

func (o envOption) apply(args *[]string) {
	if value, ok := os.LookupEnv(o.varName); ok {
		*args = append(*args, "--setenv", o.varName, value)
	}
}

func (o bwrapArgOption) apply(args *[]string) {
	*args = append(*args, o.flag)
	*args = append(*args, o.values...)
}

func mirrorHostPath(path, flag string) ([]string, error) {
	resolved, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(resolved); err != nil {
		return nil, err
	}

	args := symlinkBindArgs(path, flag)
	args = append(args, flag, resolved, resolved)
	return args, nil
}

func symlinkBindArgs(path, bindFlag string) []string {
	var args []string
	for current := path; ; {
		info, err := os.Lstat(current)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			return args
		}

		args = append(args, bindFlag, current, current)

		target, err := os.Readlink(current)
		if err != nil {
			return args
		}

		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(current), target)
		}
		current = target
	}
}

// cwdBindArgs returns bwrap arguments to share the CWD read-write.
// Symlinks in the path are resolved so that bwrap always operates on real
// directories — bwrap cannot create mount points through symlink components.
func cwdBindArgs(cwd string) ([]string, error) {
	realCwd, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return nil, err
	}
	return []string{"--bind", realCwd, realCwd, "--chdir", realCwd}, nil
}
