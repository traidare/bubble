package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
)

const usage = `Usage: bubble [OPTIONS] -- PROGRAM [ARGS...]

Options:
-n              Allow network access
-p              Do not share current working directory
-H              Use an isolated HOME
--id ID     	Name isolated directories (default: PROGRAM)
--host-pid      Use the host PID namespace
-R, --xdg-runtime
                Use a private XDG_RUNTIME_DIR
-r PATH         Mount PATH read-only (repeatable)
-w PATH         Mount PATH read-write (repeatable)
--device PATH   Mount a device at the same path (repeatable)
--args-file FILE
                Load options from a JSON array (repeatable)
-e VAR          Set environment variable VAR from current environment (repeatable)
--dry-run       Print the bwrap command without executing it
-h, --help      Show this help message

Any other option (before --) is directly passed to bwrap.
`

var (
	defaultNamespaceArgs = []string{"--unshare-all"}

	hostPIDNamespaceArgs = []string{
		"--unshare-user-try", "--unshare-ipc", "--unshare-net",
		"--unshare-uts", "--unshare-cgroup-try",
	}

	baseArgs = []string{
		"--die-with-parent", "--new-session",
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
	command           []string
	shareCwd          bool
	dryRun            bool
	isolatedHome      bool
	sandboxID         string
	enableNetwork     bool
	hostPID           bool
	privateRuntimeDir bool
	whitelistEnv      bool
	extraOptions      []ExtraOption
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
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			os.Exit(processExitCode(exitErr))
		}
		fmt.Fprintln(os.Stderr, err.Error())
		os.Exit(1)
	}
}

func (c *Config) Run() error {
	if len(c.command) == 0 {
		return ErrMissingCommand
	}
	bwrapArgs, err := c.bwrapArgs()
	if err != nil {
		return err
	}

	args := append(append(bwrapArgs, "--"), c.command...)
	if c.dryRun {
		fmt.Println(shellJoin(append([]string{"bwrap"}, args...)))
		return nil
	}

	cmd := exec.Command("bwrap", args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr

	if err := cmd.Run(); err != nil {
		return err
	}
	return nil
}

func (c *Config) bwrapArgs() ([]string, error) {
	sandboxID, err := c.resolvedSandboxID()
	if err != nil {
		return nil, err
	}

	var bwrapArgs []string
	if c.hostPID {
		bwrapArgs = append(bwrapArgs, hostPIDNamespaceArgs...)
	} else {
		bwrapArgs = append(bwrapArgs, defaultNamespaceArgs...)
	}
	bwrapArgs = append(bwrapArgs, baseArgs...)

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
		isolatedPath, err := isolatedHomePath(homeDir, sandboxID)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve isolated home: %w", err)
		}
		if !c.dryRun {
			if err := os.MkdirAll(isolatedPath, 0o755); err != nil {
				return nil, fmt.Errorf("failed to create isolated home: %w", err)
			}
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
		if err := opt.apply(&bwrapArgs); err != nil {
			return nil, err
		}
	}

	if c.isolatedHome || c.privateRuntimeDir {
		bwrapArgs = append(bwrapArgs, "--setenv", "BUBBLE_ID", sandboxID)
	}

	if c.privateRuntimeDir {
		runtimeDir := privateRuntimeDirPath(sandboxID)
		if !c.dryRun {
			if _, err := preparePrivateRuntimeDir(sandboxID); err != nil {
				return nil, fmt.Errorf("failed to prepare private runtime: %w", err)
			}
		}
		bwrapArgs = append(
			bwrapArgs,
			"--bind", runtimeDir, runtimeDir,
			"--setenv", "XDG_RUNTIME_DIR", runtimeDir,
			"--setenv", "BUBBLE_RUNTIME_DIR", runtimeDir,
		)
	}

	if c.shareCwd {
		cwd, err := os.Getwd()
		if err != nil {
			return nil, fmt.Errorf("could not get CWD: %w", err)
		}

		if c.isolatedHome && cwd == homeDir {
			fmt.Fprintf(os.Stderr, "Not sharing CWD %q, since `isolatedHome` was enabled...\n", homeDir)
		} else {
			cwdArgs, err := cwdBindArgs(cwd, bwrapArgs)
			if err != nil {
				return nil, fmt.Errorf("could not bind CWD: %w", err)
			}
			bwrapArgs = append(bwrapArgs, cwdArgs...)
		}
	}
	return bwrapArgs, nil
}

var ErrMissingCommand = errors.New("no command specified")

func (c *Config) parseArgs(args []string) error {
	return c.parseOptions(args, "")
}

// fileDir is nonempty for options read from an argument file. Such files cannot
// supply a command or include other files, and their path shortcuts are relative
// to their own directory.
func (c *Config) parseOptions(args []string, fileDir string) error {
	popArg := func(flag string, args *[]string) (string, error) {
		if len(*args) == 0 || (*args)[0] == "--" || (*args)[0] == "" {
			return "", fmt.Errorf("%s requires a value", flag)
		}
		val := (*args)[0]
		*args = (*args)[1:]
		return val, nil
	}

	for len(args) > 0 {
		arg := args[0]
		args = args[1:]

		switch arg {
		case "--":
			if fileDir != "" {
				return errors.New("argument files may contain options only, not -- or a command")
			}
			if len(args) == 0 {
				return ErrMissingCommand
			}
			c.command = args
			return nil
		case "-h", "--help":
			if fileDir != "" {
				return errors.New("help is not an argument-file option")
			}
			fmt.Print(usage)
			os.Exit(0)
		case "--args-file":
			if fileDir != "" {
				return errors.New("argument files cannot include other argument files")
			}
			path, err := popArg(arg, &args)
			if err != nil {
				return err
			}
			if err := c.readArgsFile(path); err != nil {
				return err
			}
		case "--dry-run":
			c.dryRun = true
		case "-n":
			c.enableNetwork = true
		case "-p":
			c.shareCwd = false
		case "-H":
			c.isolatedHome = true
		case "--id":
			id, err := popArg(arg, &args)
			if err != nil {
				return err
			}
			if err := validateSandboxID(id); err != nil {
				return err
			}
			c.sandboxID = id
		case "--host-pid":
			c.hostPID = true
		case "-R", "--xdg-runtime":
			c.privateRuntimeDir = true
		case "-r", "-w", "--device":
			path, err := popArg(arg, &args)
			if err != nil {
				return err
			}
			if fileDir != "" && !filepath.IsAbs(path) {
				path = filepath.Join(fileDir, path)
			}
			if err := validatePath(path); err != nil {
				return fmt.Errorf("%s %q: %w", arg, path, err)
			}
			switch arg {
			case "-r":
				c.extraOptions = append(c.extraOptions, pathROOption{path})
			case "-w":
				c.extraOptions = append(c.extraOptions, pathRWOption{path})
			case "--device":
				c.extraOptions = append(c.extraOptions, pathDeviceOption{path})
			}
		case "-e":
			envVar, err := popArg(arg, &args)
			if err != nil {
				return err
			}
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
				if fileDir != "" {
					return fmt.Errorf("argument files may contain options only, found %q", arg)
				}
				c.command = append([]string{arg}, args...)
				return nil
			}
		}
	}

	if fileDir != "" {
		return nil
	}
	return ErrMissingCommand
}

func (c *Config) readArgsFile(path string) error {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(absolute)
	if err != nil {
		return fmt.Errorf("argument file %q: %w", path, err)
	}
	var values []any
	if err := json.Unmarshal(data, &values); err != nil {
		return fmt.Errorf("argument file %q: expected a JSON array of strings: %w", path, err)
	}
	if values == nil {
		return fmt.Errorf("argument file %q: expected a JSON array of strings", path)
	}
	args := make([]string, len(values))
	for i, value := range values {
		var ok bool
		if args[i], ok = value.(string); !ok {
			return fmt.Errorf("argument file %q: element %d must be a string", path, i+1)
		}
	}
	if err := c.parseOptions(args, filepath.Dir(absolute)); err != nil {
		return fmt.Errorf("argument file %q: %w", path, err)
	}
	return nil
}

func processExitCode(err *exec.ExitError) int {
	if status, ok := err.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return 128 + int(status.Signal())
	}
	return err.ExitCode()
}

var sandboxIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

func validateSandboxID(id string) error {
	if !sandboxIDPattern.MatchString(id) {
		return fmt.Errorf(
			"invalid sandbox ID %q: expected [A-Za-z0-9][A-Za-z0-9._-]*",
			id,
		)
	}
	return nil
}

func normalizeSandboxID(commandPath string) string {
	base := filepath.Base(commandPath)
	var normalized strings.Builder

	for _, char := range base {
		switch {
		case char >= 'a' && char <= 'z',
			char >= 'A' && char <= 'Z',
			char >= '0' && char <= '9',
			char == '.', char == '_', char == '-':
			normalized.WriteRune(char)
		default:
			normalized.WriteByte('-')
		}
	}

	id := strings.TrimLeft(normalized.String(), "._-")
	if id == "" {
		return "sandbox"
	}
	return id
}

func (c *Config) resolvedSandboxID() (string, error) {
	if !c.isolatedHome && !c.privateRuntimeDir {
		return "", nil
	}
	if c.sandboxID != "" {
		if err := validateSandboxID(c.sandboxID); err != nil {
			return "", err
		}
		return c.sandboxID, nil
	}
	if len(c.command) == 0 {
		return "", ErrMissingCommand
	}
	return normalizeSandboxID(c.command[0]), nil
}

func isolatedHomePath(homeDir, sandboxID string) (string, error) {
	if homeDir == "" {
		return "", errors.New("HOME is not set")
	}
	if !filepath.IsAbs(homeDir) {
		return "", fmt.Errorf("HOME must be absolute, got %q", homeDir)
	}
	return filepath.Join(homeDir, ".var", "app", "internal.bubble."+sandboxID), nil
}

func runtimeRoot() string {
	if runtimeDir := os.Getenv("XDG_RUNTIME_DIR"); runtimeDir != "" {
		return runtimeDir
	}
	return fmt.Sprintf("/run/user/%d", os.Getuid())
}

func privateRuntimeDirPath(sandboxID string) string {
	return filepath.Join(runtimeRoot(), "bubble", sandboxID)
}

func preparePrivateRuntimeDir(sandboxID string) (string, error) {
	root := runtimeRoot()
	if err := validateSecureRuntimeDir(root); err != nil {
		return "", fmt.Errorf("invalid runtime root %q: %w", root, err)
	}

	sandboxDir := privateRuntimeDirPath(sandboxID)
	if err := ensureSecureRuntimeDir(filepath.Dir(sandboxDir)); err != nil {
		return "", err
	}
	if err := ensureSecureRuntimeDir(sandboxDir); err != nil {
		return "", err
	}
	return sandboxDir, nil
}

func ensureSecureRuntimeDir(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.Mkdir(path, 0o700); err != nil {
			return fmt.Errorf("create runtime directory %q: %w", path, err)
		}
		info, err = os.Lstat(path)
		if err != nil {
			return fmt.Errorf("inspect created runtime directory %q: %w", path, err)
		}
	}
	if err != nil {
		return fmt.Errorf("inspect runtime directory %q: %w", path, err)
	}
	return validateSecureRuntimeDirInfo(path, info)
}

func validateSecureRuntimeDir(path string) error {
	if !filepath.IsAbs(path) {
		return errors.New("path must be absolute")
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	return validateSecureRuntimeDirInfo(path, info)
}

func validateSecureRuntimeDirInfo(path string, info os.FileInfo) error {
	if info.Mode()&os.ModeSymlink != 0 {
		return errors.New("path must not be a symlink")
	}
	if !info.IsDir() {
		return errors.New("path is not a directory")
	}
	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("permissions must not grant group or other access (mode %04o)", info.Mode().Perm())
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("could not determine directory owner")
	}
	if int(stat.Uid) != os.Getuid() {
		return fmt.Errorf("directory is owned by uid %d, expected %d", stat.Uid, os.Getuid())
	}
	probe, err := os.CreateTemp(path, ".bubble-write-test-*")
	if err != nil {
		return fmt.Errorf("directory is not writable: %w", err)
	}
	probePath := probe.Name()
	if err := probe.Close(); err != nil {
		os.Remove(probePath)
		return fmt.Errorf("close runtime directory write test: %w", err)
	}
	if err := os.Remove(probePath); err != nil {
		return fmt.Errorf("remove runtime directory write test: %w", err)
	}
	return nil
}

var shellSafePattern = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

// shellJoin joins args into a string that can be pasted into a POSIX shell.
func shellJoin(args []string) string {
	quoted := make([]string, len(args))
	for i, arg := range args {
		if shellSafePattern.MatchString(arg) {
			quoted[i] = arg
		} else {
			quoted[i] = "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
		}
	}
	return strings.Join(quoted, " ")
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
	apply(args *[]string) error
}

type (
	pathROOption     struct{ path string }
	pathRWOption     struct{ path string }
	pathDeviceOption struct{ path string }
	envOption        struct{ varName string }
	bwrapArgOption   struct {
		flag   string
		values []string
	}
)

func (o pathROOption) apply(args *[]string) error {
	return appendHostPath(args, o.path, "--ro-bind")
}

func (o pathRWOption) apply(args *[]string) error {
	return appendHostPath(args, o.path, "--bind")
}

func (o pathDeviceOption) apply(args *[]string) error {
	return appendHostPath(args, o.path, "--dev-bind")
}

func appendHostPath(args *[]string, path, flag string) error {
	optArgs, err := mirrorHostPath(path, flag)
	if err != nil {
		return fmt.Errorf("mount %q: %w", path, err)
	}
	*args = append(*args, optArgs...)
	return nil
}

func (o envOption) apply(args *[]string) error {
	if value, ok := os.LookupEnv(o.varName); ok {
		*args = append(*args, "--setenv", o.varName, value)
	}
	return nil
}

func (o bwrapArgOption) apply(args *[]string) error {
	*args = append(*args, o.flag)
	*args = append(*args, o.values...)
	return nil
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
// It's bound at its real path, and at its symlinked path unless sandboxArgs
// already expose the symlinks (bwrap can't mount on symlinks).
func cwdBindArgs(cwd string, sandboxArgs []string) ([]string, error) {
	realCwd, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return nil, err
	}
	args := []string{"--bind", realCwd, realCwd}
	if cwd != realCwd && !symlinksVisible(slices.Concat(sandboxArgs, args), cwd, realCwd) {
		args = append(args, "--bind", realCwd, cwd)
	}
	return append(args, "--chdir", cwd), nil
}

// symlinksVisible reports whether path's symlinks are below the last bind
// mount in args covering path, and that mount mirrors the host.
func symlinksVisible(args []string, path, realPath string) bool {
	var dest string
	var mirrored bool
	for i := 0; i+2 < len(args); i++ {
		switch args[i] {
		case "--bind", "--ro-bind", "--dev-bind", "--bind-try", "--ro-bind-try", "--dev-bind-try":
			src, dst := filepath.Clean(args[i+1]), filepath.Clean(args[i+2])
			if dst == path || strings.HasPrefix(path, strings.TrimSuffix(dst, "/")+"/") {
				dest, mirrored = dst, src == dst
			}
		}
	}
	if !mirrored {
		return false
	}
	realDest, err := filepath.EvalSymlinks(dest)
	return err == nil && filepath.Join(realDest, strings.TrimPrefix(path, dest)) != realPath
}
