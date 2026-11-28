package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"iter"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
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
--deny-write PATH
                Fail if a writable mount contains PATH or a symlink on the
                way to it, or lies within PATH (repeatable)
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

	// The bwrap options that bubble knows: their number of values, and how many
	// of the first ones are sources that the sandbox can write. Missing, as
	// --deny-write cannot check them, are --args, which reads more options from a
	// descriptor, and --not-a-security-boundary, which can leave read-only
	// submounts writable.
	bwrapOptions = map[string]struct{ values, writable int }{
		"--version": {}, "--level-prefix": {},
		"--unshare-user": {}, "--unshare-pid": {}, "--unshare-cgroup": {}, "--disable-userns": {},
		"--assert-userns-disabled": {}, "--clearenv": {}, "--as-pid-1": {},
		"--unshare-all": {}, "--share-net": {}, "--unshare-user-try": {}, "--unshare-ipc": {},
		"--unshare-net": {}, "--unshare-uts": {}, "--unshare-cgroup-try": {},
		"--new-session": {}, "--die-with-parent": {},

		"--argv0": {1, 0}, "--chdir": {1, 0}, "--remount-ro": {1, 0}, "--overlay-src": {1, 0},
		"--tmp-overlay": {1, 0}, "--ro-overlay": {1, 0}, "--tmpfs": {1, 0}, "--dir": {1, 0},
		"--proc": {1, 0}, "--dev": {1, 0}, "--mqueue": {1, 0}, "--exec-label": {1, 0},
		"--file-label": {1, 0}, "--lock-file": {1, 0}, "--sync-fd": {1, 0}, "--block-fd": {1, 0},
		"--userns-block-fd": {1, 0}, "--info-fd": {1, 0}, "--json-status-fd": {1, 0},
		"--seccomp": {1, 0}, "--add-seccomp-fd": {1, 0}, "--userns": {1, 0}, "--userns2": {1, 0},
		"--pidns": {1, 0}, "--unsetenv": {1, 0}, "--uid": {1, 0}, "--gid": {1, 0},
		"--hostname": {1, 0}, "--cap-add": {1, 0}, "--cap-drop": {1, 0}, "--perms": {1, 0},
		"--size": {1, 0},

		"--setenv": {2, 0}, "--chmod": {2, 0}, "--ro-bind": {2, 0}, "--ro-bind-try": {2, 0},
		"--ro-bind-fd": {2, 0}, "--file": {2, 0}, "--bind-data": {2, 0}, "--ro-bind-data": {2, 0},
		"--symlink": {2, 0}, "--bind": {2, 1}, "--bind-try": {2, 1}, "--dev-bind": {2, 1},
		"--dev-bind-try": {2, 1}, "--bind-fd": {2, 1},

		"--overlay": {3, 2},
	}

	// The host devices that bwrap's --dev binds writable, besides the terminal
	// on standard output.
	devNodes = []string{"/dev/null", "/dev/zero", "/dev/full", "/dev/random", "/dev/urandom", "/dev/tty"}
)

const (
	oPath = 0o10000000 // O_PATH, missing from syscall
	wOK   = 2          // W_OK, missing from syscall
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
	deniedWrites      []string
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
	bwrapArgs, pinned, err := c.bwrapArgs()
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

	err = cmd.Start()
	for _, f := range pinned {
		f.Close() // so that no later child inherits it
	}
	if err != nil {
		return err
	}
	return cmd.Wait()
}

// bwrapArgs returns the bwrap options, and the descriptors of checked
// --deny-write mounts that bwrap must inherit. Unless in a dry run, it creates
// the isolated HOME and private runtime directory after checking them.
func (c *Config) bwrapArgs() ([]string, []*os.File, error) {
	args, dirs, err := c.uncheckedBwrapArgs()
	if err != nil {
		return nil, nil, err
	}
	if c.dryRun || dirs != (sandboxDirs{}) {
		checked, _, err := c.checkDenyWrite(args, dirs, false)
		if err != nil || c.dryRun {
			return checked, nil, err
		}
		if err := dirs.create(); err != nil {
			return nil, nil, err
		}
	}
	return c.checkDenyWrite(args, dirs, true)
}

type sandboxDirs struct{ home, runtime string }

func (d sandboxDirs) has(path string) bool {
	return path != "" && (path == d.home || path == d.runtime)
}

func (d sandboxDirs) create() error {
	if d.home != "" {
		if err := os.MkdirAll(d.home, 0o755); err != nil {
			return fmt.Errorf("failed to create isolated home: %w", err)
		}
	}
	if d.runtime != "" {
		if err := preparePrivateRuntimeDir(d.runtime); err != nil {
			return fmt.Errorf("failed to prepare private runtime: %w", err)
		}
	}
	return nil
}

func (c *Config) uncheckedBwrapArgs() ([]string, sandboxDirs, error) {
	var dirs sandboxDirs
	sandboxID, err := c.resolvedSandboxID()
	if err != nil {
		return nil, dirs, err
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
		if dirs.home, err = isolatedHomePath(homeDir, sandboxID); err != nil {
			return nil, dirs, fmt.Errorf("failed to resolve isolated home: %w", err)
		}
		bwrapArgs = append(bwrapArgs, "--bind", dirs.home, homeDir)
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
			return nil, dirs, err
		}
	}

	if c.isolatedHome || c.privateRuntimeDir {
		bwrapArgs = append(bwrapArgs, "--setenv", "BUBBLE_ID", sandboxID)
	}

	if c.privateRuntimeDir {
		dirs.runtime = privateRuntimeDirPath(sandboxID)
		bwrapArgs = append(
			bwrapArgs,
			"--bind", dirs.runtime, dirs.runtime,
			"--setenv", "XDG_RUNTIME_DIR", dirs.runtime,
			"--setenv", "BUBBLE_RUNTIME_DIR", dirs.runtime,
		)
	}

	if c.shareCwd {
		cwd, err := os.Getwd()
		if err != nil {
			return nil, dirs, fmt.Errorf("could not get CWD: %w", err)
		}

		if c.isolatedHome && cwd == homeDir {
			fmt.Fprintf(os.Stderr, "Not sharing CWD %q, since `isolatedHome` was enabled...\n", homeDir)
		} else {
			cwdArgs, err := cwdBindArgs(cwd, bwrapArgs)
			if err != nil {
				return nil, dirs, fmt.Errorf("could not bind CWD: %w", err)
			}
			bwrapArgs = append(bwrapArgs, cwdArgs...)
		}
	}
	return bwrapArgs, dirs, nil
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
		case "-r", "-w", "--device", "--deny-write":
			path, err := popArg(arg, &args)
			if err != nil {
				return err
			}
			if fileDir != "" && !filepath.IsAbs(path) {
				path = fileDir + "/" + path // without applying .. before symlinks
			}
			switch arg {
			case "--deny-write":
				c.deniedWrites = append(c.deniedWrites, path)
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
			if !strings.HasPrefix(arg, "-") {
				if fileDir != "" {
					return fmt.Errorf("argument files may contain options only, found %q", arg)
				}
				c.command = append([]string{arg}, args...)
				return nil
			}
			n, known := bwrapValues(arg, args)
			if known && (len(args) < n || slices.Contains(args[:n], "--")) {
				return fmt.Errorf("%s is missing a value", arg)
			}
			c.extraOptions = append(c.extraOptions, bwrapArgOption{flag: arg, values: args[:n]})
			args = args[n:]
		}
	}

	if fileDir != "" {
		return nil
	}
	return ErrMissingCommand
}

func (c *Config) readArgsFile(path string) error {
	absolute, err := absolutePath(path)
	if err != nil {
		return fmt.Errorf("argument file %q: %w", path, err)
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

func preparePrivateRuntimeDir(sandboxDir string) error {
	root := runtimeRoot()
	if err := validateSecureRuntimeDir(root); err != nil {
		return fmt.Errorf("invalid runtime root %q: %w", root, err)
	}
	if err := ensureSecureRuntimeDir(filepath.Dir(sandboxDir)); err != nil {
		return err
	}
	return ensureSecureRuntimeDir(sandboxDir)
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

// mirrorHostPath returns the options that mount path at its absolute path, and
// at each further symlink on the way to its target.
func mirrorHostPath(path, flag string) ([]string, error) {
	resolved, err := absolutePath(path)
	if err != nil {
		return nil, err
	}
	args := []string{flag, resolved, resolved}
	for links := 0; links < 40; links++ { // the kernel's limit
		target, err := os.Readlink(resolved)
		if err != nil {
			break // not a symlink
		}
		if !filepath.IsAbs(target) {
			target = filepath.Dir(resolved) + "/" + target
		}
		if resolved, err = absolutePath(target); err != nil {
			return nil, err
		}
		if info, err := os.Lstat(resolved); err != nil || info.Mode()&fs.ModeSymlink == 0 {
			break // the target, which the first mount shows
		}
		args = append(args, flag, resolved, resolved)
	}
	return args, nil
}

// bwrapValues returns how many of args the bwrap option name takes as values:
// as many as Bubblewrap takes if bubble knows the option, or else the arguments
// up to the next one that starts with -.
func bwrapValues(name string, args []string) (n int, known bool) {
	if option, ok := bwrapOptions[name]; ok {
		return option.values, true
	}
	for n < len(args) && !strings.HasPrefix(args[n], "-") {
		n++
	}
	return n, false
}

// splitOptions yields each option in bwrap args with its values.
func splitOptions(args []string) iter.Seq[[]string] {
	return func(yield func([]string) bool) {
		for len(args) > 0 {
			n, _ := bwrapValues(args[0], args[1:])
			n = min(1+n, len(args))
			if !yield(args[:n]) {
				return
			}
			args = args[n:]
		}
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
	for option := range splitOptions(args) {
		switch option[0] {
		case "--bind", "--ro-bind", "--dev-bind", "--bind-try", "--ro-bind-try", "--dev-bind-try", "--bind-fd", "--ro-bind-fd":
			if len(option) < 3 {
				continue // missing values
			}
			src, dst := filepath.Clean(option[1]), filepath.Clean(option[2])
			if strings.HasSuffix(option[0], "-fd") {
				src = "" // unless the descriptor is a path
				if fd, err := strconv.Atoi(option[1]); err == nil {
					src, _ = descriptorPath(fd)
				}
			}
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

// checkDenyWrite fails if a writable mount in args contains a --deny-write path
// or a symlink on the way to it, which the sandbox could redirect, or lies
// within the path. With pin, it passes --bind sources as descriptors, as bwrap
// would otherwise resolve their paths again, which may have changed in between.
// Without, it checks missing planned directories at the physical paths they
// would have. Device and overlay sources, which bwrap only takes as paths, must
// be held in place.
func (c *Config) checkDenyWrite(args []string, planned sandboxDirs, pin bool) ([]string, []*os.File, error) {
	var denied []string
	for _, path := range c.deniedWrites {
		resolved, links, err := physicalPath(path)
		if err != nil {
			return nil, nil, fmt.Errorf("--deny-write %s: %w", path, err)
		}
		denied = append(append(denied, resolved), links...)
	}
	if len(denied) == 0 {
		return args, nil, nil
	}
	checked := make([]string, 0, len(args))
	var pinned []*os.File
	fail := func(err error) ([]string, []*os.File, error) {
		for _, f := range pinned {
			f.Close()
		}
		return nil, nil, err
	}
	overlap := func(path string) string {
		for _, p := range denied {
			if within(path, p) || within(p, path) {
				return p
			}
		}
		return ""
	}
	for tokens := range splitOptions(args) {
		name := tokens[0]
		option, ok := bwrapOptions[name]
		if !ok {
			return fail(fmt.Errorf("--deny-write cannot check the Bubblewrap option %s", name))
		}
		if len(tokens) < 1+option.values {
			return fail(fmt.Errorf("%s is missing a value", name))
		}
		start := len(checked)
		checked = append(checked, tokens...)
		for j := range option.writable {
			source := &checked[start+1+j]
			path, f, err := writableSource(name, *source, pin)
			if errors.Is(err, fs.ErrNotExist) && strings.HasSuffix(name, "-try") {
				checked = checked[:start] // as bwrap would skip it, unless it appears unchecked
				break
			} else if errors.Is(err, fs.ErrNotExist) && !pin && planned.has(*source) {
				path, _, err = physicalPath(*source)
			}
			if err != nil {
				return fail(fmt.Errorf("%s %s: %w", name, *source, err))
			}
			if f != nil {
				pinned = append(pinned, f)
			}
			if p := overlap(path); p != "" {
				return fail(fmt.Errorf("%s %s would let the sandbox write %s (--deny-write)", name, *source, p))
			}
			if name == "--dev-bind" || name == "--dev-bind-try" || name == "--overlay" {
				if err := heldInPlace(path); err != nil {
					return fail(fmt.Errorf("%s %s: %w (--deny-write)", name, *source, err))
				}
			}
			if f != nil {
				checked[start], *source = "--bind-fd", strconv.Itoa(int(f.Fd()))
			} else if name != "--bind-fd" {
				*source = path
			}
		}
		if name == "--dev" {
			devices, err := devices()
			if err != nil {
				return fail(fmt.Errorf("--dev %s: %w", checked[start+1], err))
			}
			for _, device := range devices {
				if p := overlap(device); p != "" {
					return fail(fmt.Errorf("--dev %s binds %s, which would let the sandbox write %s (--deny-write)", checked[start+1], device, p))
				}
			}
		}
	}
	return checked, pinned, nil
}

// heldInPlace fails if a process of the user's could replace path, by changing a
// directory above it, which the user can write or, as its owner, make writable.
func heldInPlace(path string) error {
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		var st syscall.Stat_t
		if err := syscall.Stat(dir, &st); err != nil {
			return err
		}
		if int(st.Uid) == os.Getuid() || syscall.Access(dir, wOK) == nil {
			return fmt.Errorf("a process of yours could replace it in %s before Bubblewrap mounts it", dir)
		}
		if dir == "/" {
			return nil
		}
	}
}

// devices returns the physical paths of the host devices that bwrap's --dev
// binds writable, including the terminal on standard output, which it inherits.
func devices() ([]string, error) {
	var paths []string
	for _, device := range devNodes {
		path, _, err := writableSource("--dev", device, false)
		if errors.Is(err, fs.ErrNotExist) {
			continue // bwrap fails to bind it
		} else if err != nil {
			return nil, err
		}
		paths = append(paths, path)
	}
	var termios syscall.Termios
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, 1, syscall.TCGETS, uintptr(unsafe.Pointer(&termios))); errno == 0 {
		path, err := descriptorPath(1) // like ttyname
		if err != nil {
			return nil, err
		}
		paths = append(paths, path)
	}
	return paths, nil
}

// writableSource returns the physical path of a writable mount's source. With
// pin, it also returns a --bind or --bind-try source opened as a descriptor that
// child processes inherit, which the caller closes.
func writableSource(option, source string, pin bool) (string, *os.File, error) {
	if option == "--bind-fd" {
		fd, err := strconv.Atoi(source) // bwrap reads what Atoi accepts as the same number
		if err != nil || fd < 0 {
			return "", nil, errors.New("not a descriptor number")
		}
		path, err := descriptorPath(fd)
		return path, nil, err
	}
	// bwrap inherits a pinned descriptor at its number, whereas cmd.ExtraFiles
	// would move it over descriptors that bubble inherited
	pin = pin && (option == "--bind" || option == "--bind-try")
	flags := oPath | syscall.O_CLOEXEC
	if pin {
		flags = oPath
	}
	// Like bwrap, resolve the path's components in order, from the working directory
	fd, err := syscall.Open(source, flags, 0)
	if err != nil {
		return "", nil, err
	}
	path, err := descriptorPath(fd)
	if err != nil || !pin {
		syscall.Close(fd)
		return path, nil, err
	}
	return path, os.NewFile(uintptr(fd), source), nil
}

// descriptorPath returns the path that the kernel reports for fd, which bwrap
// resolves when mounting it.
func descriptorPath(fd int) (string, error) {
	path, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(fd))
	if err == nil && !filepath.IsAbs(path) {
		err = fmt.Errorf("descriptor %d is %s, not a path", fd, path)
	}
	return path, err
}

// absolutePath returns an existing path from the working directory without .
// and .., like filepath.Abs, but applies a .. after resolving the symlinks
// before it, like the kernel.
func absolutePath(path string) (string, error) {
	if _, err := os.Stat(path); err != nil { // first, as resolving drops what precedes a ..
		return "", err
	}
	i := strings.LastIndex("/"+path+"/", "/../")
	if i < 0 {
		return filepath.Abs(path)
	}
	dir, _, err := physicalPath(path[:i+2])
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, path[i+2:]), nil
}

// physicalPath resolves the symlinks of path in order, like the kernel, so that
// a .. after a symlink leaves its target, and also returns the physical paths of
// these symlinks. It keeps missing components, for --deny-write paths and
// planned directories, but fails for a dangling symlink, whose target could
// appear anywhere.
func physicalPath(path string) (resolved string, links []string, err error) {
	if !filepath.IsAbs(path) {
		wd, err := os.Getwd()
		if err != nil {
			return "", nil, err
		}
		path = wd + "/" + path
	}
	resolved = "/"
	for path != "" {
		var name string
		name, path, _ = strings.Cut(path, "/")
		switch name {
		case "", ".":
			continue
		case "..":
			resolved = filepath.Dir(resolved)
			continue
		}
		next := filepath.Join(resolved, name)
		info, err := os.Lstat(next)
		if errors.Is(err, fs.ErrNotExist) || err == nil && info.Mode()&fs.ModeSymlink == 0 {
			resolved = next
			continue
		} else if err != nil {
			return "", nil, err
		}
		if _, err := os.Stat(next); errors.Is(err, fs.ErrNotExist) {
			return "", nil, fmt.Errorf("%s is a dangling symlink", next)
		} else if err != nil {
			return "", nil, err
		}
		target, err := os.Readlink(next)
		if err != nil {
			return "", nil, err
		}
		if links = append(links, next); len(links) > 255 {
			return "", nil, fmt.Errorf("%s: too many levels of symbolic links", next)
		}
		if filepath.IsAbs(target) {
			resolved = "/"
		}
		path = target + "/" + path
	}
	return resolved, links, nil
}

// within reports whether path is dir or inside it, or whether they cannot be
// compared.
func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err != nil || rel != ".." && !strings.HasPrefix(rel, "../")
}
