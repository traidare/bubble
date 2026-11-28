package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

func TestArgumentFiles(t *testing.T) {
	root := t.TempDir()
	data := filepath.Join(root, "data with spaces")
	if err := os.Mkdir(data, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "options.json")
	if err := os.WriteFile(file, []byte(`["--id","files","-r","data with spaces","--device","/dev/null"]`), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &Config{}
	if err := c.parseArgs([]string{"--id", "before", "--args-file", file, "--id", "after", "-w", data, "--", "app", "--args-file", "literal"}); err != nil {
		t.Fatal(err)
	}
	if c.sandboxID != "after" {
		t.Fatalf("option order lost: %q", c.sandboxID)
	}
	if !reflect.DeepEqual(c.command, []string{"app", "--args-file", "literal"}) {
		t.Fatalf("command changed: %q", c.command)
	}
	var got []string
	for _, opt := range c.extraOptions {
		if err := opt.apply(&got); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{"--ro-bind", data, data, "--dev-bind", "/dev/null", "/dev/null", "--bind", data, data}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	if err := (&Config{}).parseArgs([]string{"--args-file", file + "/../options.json", "--", "app"}); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("read an argument file through a file: %v", err)
	}
}

func TestArgumentFileErrors(t *testing.T) {
	for _, content := range []string{`null`, `{}`, `[1]`, `[null]`, `[] trailing`, `["app"]`, `["--","app"]`, `["-r"]`, `["--args-file","other"]`, `["--help"]`} {
		t.Run(content, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "bad.json")
			if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			err := (&Config{}).parseArgs([]string{"--args-file", file, "--", "app"})
			if err == nil || !strings.Contains(err.Error(), file) {
				t.Fatalf("expected an error naming %s, got %v", file, err)
			}
		})
	}
	for _, args := range [][]string{{"--"}, {"--args-file"}, {"--device"}, {"--args-file", "/no/such/options.json", "--", "app"}} {
		if err := (&Config{}).parseArgs(args); err == nil {
			t.Fatalf("accepted invalid arguments %q", args)
		}
	}
}

func TestRemovedMountFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "removed")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	c := &Config{command: []string{"true"}}
	if err := c.parseArgs([]string{"-r", path, "--", "true"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.bwrapArgs(); err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("expected mount failure, got %v", err)
	}
}

func TestDryRunDoesNotCreateDirectories(t *testing.T) {
	home := filepath.Join(t.TempDir(), "absent-home")
	runtime := filepath.Join(t.TempDir(), "absent-runtime")
	t.Setenv("HOME", home)
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	c := &Config{command: []string{"true"}, sandboxID: "dry", dryRun: true, isolatedHome: true, privateRuntimeDir: true}
	if _, _, err := c.bwrapArgs(); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{home, runtime} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("dry run created %q", path)
		}
	}
}

func TestRunExitStatusAndCommandArguments(t *testing.T) {
	// Substitute bwrap to test the process boundary without requiring namespaces.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "bwrap"), []byte("#!/bin/sh\nwhile [ \"$1\" != -- ]; do shift; done\nshift\nexec \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	c := &Config{command: []string{"/bin/sh", "-c", `test "$1" = 'a b;$x' && exit 42`, "sh", "a b;$x"}}
	err := c.Run()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || processExitCode(exitErr) != 42 {
		t.Fatalf("exit status/argv lost: %v", err)
	}
}

func TestCwdBindArgs_NoSymlinks(t *testing.T) {
	dir := t.TempDir()

	got, err := cwdBindArgs(dir, nil)
	if err != nil {
		t.Fatalf("cwdBindArgs(%q) returned error: %v", dir, err)
	}

	want := []string{"--bind", dir, dir, "--chdir", dir}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("cwdBindArgs(%q)\n got: %v\nwant: %v", dir, got, want)
	}
}

func TestCwdBindArgs_WithSymlink(t *testing.T) {
	// Create: base/real/sub  and  base/link -> real
	// CWD = base/link/sub  (contains symlink component)
	base := t.TempDir()
	realDir := filepath.Join(base, "real", "sub")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(base, "link")
	if err := os.Symlink(filepath.Join(base, "real"), linkPath); err != nil {
		t.Fatal(err)
	}

	cwdViaSymlink := filepath.Join(linkPath, "sub")
	got, err := cwdBindArgs(cwdViaSymlink, nil)
	if err != nil {
		t.Fatalf("cwdBindArgs(%q) returned error: %v", cwdViaSymlink, err)
	}

	// Should bind the real path, and preserve the symlink path for the CWD.
	want := []string{
		"--bind", realDir, realDir,
		"--bind", realDir, cwdViaSymlink,
		"--chdir", cwdViaSymlink,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("cwdBindArgs(%q)\n got: %v\nwant: %v", cwdViaSymlink, got, want)
	}
}

func TestCwdBindArgs_ChainedSymlinks(t *testing.T) {
	// Create: base/real/sub  and  base/a -> real  and  base/b -> a
	// CWD = base/b/sub  (chained symlinks)
	base := t.TempDir()
	realDir := filepath.Join(base, "real", "sub")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "real"), filepath.Join(base, "a")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "a"), filepath.Join(base, "b")); err != nil {
		t.Fatal(err)
	}

	cwdViaChain := filepath.Join(base, "b", "sub")
	got, err := cwdBindArgs(cwdViaChain, nil)
	if err != nil {
		t.Fatalf("cwdBindArgs(%q) returned error: %v", cwdViaChain, err)
	}

	want := []string{
		"--bind", realDir, realDir,
		"--bind", realDir, cwdViaChain,
		"--chdir", cwdViaChain,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("cwdBindArgs(%q)\n got: %v\nwant: %v", cwdViaChain, got, want)
	}
}

func TestCwdBindArgs_NonexistentPath(t *testing.T) {
	_, err := cwdBindArgs("/nonexistent/path/that/does/not/exist", nil)
	if err == nil {
		t.Error("cwdBindArgs on nonexistent path should return error")
	}
}

func TestCwdBindArgs_WithMounts(t *testing.T) {
	// Create: src/real/sub, src/apps/memories -> src/real, link -> src/real
	base := t.TempDir()
	src := filepath.Join(base, "src")
	realDir := filepath.Join(src, "real")
	if err := os.MkdirAll(filepath.Join(realDir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(src, "apps"), 0o755); err != nil {
		t.Fatal(err)
	}
	memories := filepath.Join(src, "apps", "memories")
	if err := os.Symlink(realDir, memories); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(realDir, link); err != nil {
		t.Fatal(err)
	}
	srcFile, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer srcFile.Close()
	srcFd := strconv.Itoa(int(srcFile.Fd()))

	tests := []struct {
		name        string
		cwd         string
		mountArgs   []string
		logicalBind bool
	}{
		{"symlink in mounted dir", memories, []string{"--ro-bind", src, src}, false},
		{"below symlink in mounted dir", filepath.Join(memories, "sub"), []string{"--ro-bind", src, src}, false},
		{"symlink in mounted root", memories, []string{"--ro-bind", "/", "/"}, false},
		{"bind option as a value", memories, []string{"--ro-bind", src, src, "--setenv", "A", "--bind", "--chdir", memories}, false},
		{"mount from other path", memories, []string{"--bind", base, src}, true},
		{"symlink in mounted descriptor", memories, []string{"--ro-bind-fd", srcFd, src}, false},
		{"descriptor mounted at other path", memories, []string{"--bind-fd", srcFd, base}, true},
		{"invalid descriptor", memories, []string{"--ro-bind-fd", "-1", src}, true},
		{"mounted symlink", link, []string{"--ro-bind", link, link}, true},
		{"below mounted symlink", filepath.Join(link, "sub"), []string{"--ro-bind", link, link}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := cwdBindArgs(tt.cwd, tt.mountArgs)
			if err != nil {
				t.Fatalf("cwdBindArgs(%q) returned error: %v", tt.cwd, err)
			}

			realCwd, err := filepath.EvalSymlinks(tt.cwd)
			if err != nil {
				t.Fatal(err)
			}
			want := []string{"--bind", realCwd, realCwd}
			if tt.logicalBind {
				want = append(want, "--bind", realCwd, tt.cwd)
			}
			want = append(want, "--chdir", tt.cwd)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("cwdBindArgs(%q)\n got: %v\nwant: %v", tt.cwd, got, want)
			}
		})
	}
}

func TestParseArgs_IsolatedHomeDefault(t *testing.T) {
	var config Config
	if err := config.parseArgs([]string{"-H", "--", "app"}); err != nil {
		t.Fatalf("parseArgs returned error: %v", err)
	}

	if !config.isolatedHome {
		t.Fatal("parseArgs did not enable isolated home")
	}
	if !reflect.DeepEqual(config.command, []string{"app"}) {
		t.Errorf("command\n got: %v\nwant: %v", config.command, []string{"app"})
	}
}

func TestParseArgs_IsolatedHomeDoesNotConsumePath(t *testing.T) {
	var config Config
	if err := config.parseArgs([]string{"-H", "/tmp/shared-home", "--", "app"}); err != nil {
		t.Fatalf("parseArgs returned error: %v", err)
	}

	if !config.isolatedHome {
		t.Fatal("parseArgs did not enable isolated home")
	}
	if !reflect.DeepEqual(config.command, []string{"/tmp/shared-home", "--", "app"}) {
		t.Errorf(
			"command\n got: %v\nwant: %v",
			config.command,
			[]string{"/tmp/shared-home", "--", "app"},
		)
	}
}

func TestParseArgsNamedIsolation(t *testing.T) {
	var config Config
	if err := config.parseArgs([]string{
		"--id", "tools",
		"-H",
		"--xdg-runtime",
		"--",
		"app",
	}); err != nil {
		t.Fatalf("parseArgs returned error: %v", err)
	}

	if config.sandboxID != "tools" {
		t.Errorf("sandboxID = %q, want tools", config.sandboxID)
	}
	if !config.isolatedHome {
		t.Fatal("parseArgs did not enable isolated home")
	}
	if !config.privateRuntimeDir {
		t.Fatal("parseArgs did not enable private runtime")
	}
	if !reflect.DeepEqual(config.command, []string{"app"}) {
		t.Errorf("command\n got: %v\nwant: %v", config.command, []string{"app"})
	}
}

func TestParseArgsNamedIsolationShortOptions(t *testing.T) {
	var config Config
	if err := config.parseArgs([]string{"--id", "tools", "-R", "app"}); err != nil {
		t.Fatalf("parseArgs returned error: %v", err)
	}

	if config.sandboxID != "tools" {
		t.Errorf("sandboxID = %q, want tools", config.sandboxID)
	}
	if !config.privateRuntimeDir {
		t.Fatal("parseArgs did not enable private runtime")
	}
}

func TestParseArgsHostPID(t *testing.T) {
	var config Config
	if err := config.parseArgs([]string{"--host-pid", "--", "app"}); err != nil {
		t.Fatalf("parseArgs returned error: %v", err)
	}

	if !config.hostPID {
		t.Fatal("parseArgs did not enable host PID namespace")
	}
	if !reflect.DeepEqual(config.command, []string{"app"}) {
		t.Errorf("command\n got: %v\nwant: %v", config.command, []string{"app"})
	}
}

func TestParseArgsRejectsMissingValues(t *testing.T) {
	for _, args := range [][]string{
		{"--id"},
		{"--id", "--"},
		{"-r"},
		{"-w"},
		{"-e"},
	} {
		var config Config
		if err := config.parseArgs(args); err == nil {
			t.Errorf("parseArgs(%v) should fail", args)
		}
	}
}

func TestParseArgsBwrapOptionValues(t *testing.T) {
	var config Config
	if err := config.parseArgs([]string{"--setenv", "A", "--deny-write", "--chmod", "0700", "", "--unknown", "x", "y", "-H", "--", "app"}); err != nil {
		t.Fatal(err)
	}
	want := []ExtraOption{
		bwrapArgOption{"--setenv", []string{"A", "--deny-write"}},
		bwrapArgOption{"--chmod", []string{"0700", ""}},
		bwrapArgOption{"--unknown", []string{"x", "y"}},
	}
	if !reflect.DeepEqual(config.extraOptions, want) || config.deniedWrites != nil || !config.isolatedHome {
		t.Errorf("parsed %+v", config)
	}
	for _, args := range [][]string{{"--setenv", "A"}, {"--setenv", "A", "--", "app"}} {
		if err := (&Config{}).parseArgs(args); err == nil || !strings.Contains(err.Error(), "--setenv is missing a value") {
			t.Errorf("parseArgs(%q): %v", args, err)
		}
	}
}

func TestValidateSandboxID(t *testing.T) {
	for _, id := range []string{"tools", "codex-2", "dev.test", "A_1"} {
		if err := validateSandboxID(id); err != nil {
			t.Errorf("validateSandboxID(%q) returned error: %v", id, err)
		}
	}

	for _, id := range []string{"", ".hidden", "-leading", "has/slash", "has space"} {
		if err := validateSandboxID(id); err == nil {
			t.Errorf("validateSandboxID(%q) should fail", id)
		}
	}
}

func TestNormalizeSandboxID(t *testing.T) {
	tests := map[string]string{
		"/nix/store/hash-app/bin/codex": "codex",
		"agent tool":                    "agent-tool",
		"...":                           "sandbox",
		"_hidden":                       "hidden",
	}

	for command, want := range tests {
		if got := normalizeSandboxID(command); got != want {
			t.Errorf("normalizeSandboxID(%q) = %q, want %q", command, got, want)
		}
	}
}

func TestResolvedSandboxID(t *testing.T) {
	explicit := Config{
		command:           []string{"codex"},
		sandboxID:         "tools",
		privateRuntimeDir: true,
	}
	got, err := explicit.resolvedSandboxID()
	if err != nil {
		t.Fatal(err)
	}
	if got != "tools" {
		t.Errorf("resolvedSandboxID() = %q, want tools", got)
	}

	implicit := Config{
		command:      []string{"/nix/store/hash-app/bin/codex"},
		isolatedHome: true,
	}
	got, err = implicit.resolvedSandboxID()
	if err != nil {
		t.Fatal(err)
	}
	if got != "codex" {
		t.Errorf("resolvedSandboxID() = %q, want codex", got)
	}

	invalid := Config{
		command:           []string{"codex"},
		sandboxID:         "../tools",
		privateRuntimeDir: true,
	}
	if _, err := invalid.resolvedSandboxID(); err == nil {
		t.Error("resolvedSandboxID should reject an invalid explicit ID")
	}
}

func TestIsolatedHomePath(t *testing.T) {
	got, err := isolatedHomePath("/home/user", "tools")
	if err != nil {
		t.Fatalf("isolatedHomePath returned error: %v", err)
	}

	want := "/home/user/.var/app/internal.bubble.tools"
	if got != want {
		t.Errorf("isolatedHomePath() = %q, want %q", got, want)
	}
}

func TestIsolatedHomePathRejectsInvalidHome(t *testing.T) {
	for _, home := range []string{"", "relative/home"} {
		if _, err := isolatedHomePath(home, "tools"); err == nil {
			t.Errorf("isolatedHomePath(%q, tools) should fail", home)
		}
	}
}

func TestPreparePrivateRuntimeDir(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_RUNTIME_DIR", root)

	want := filepath.Join(root, "bubble", "tools")
	if got := privateRuntimeDirPath("tools"); got != want {
		t.Errorf("privateRuntimeDirPath() = %q, want %q", got, want)
	}
	if err := preparePrivateRuntimeDir(want); err != nil {
		t.Fatalf("preparePrivateRuntimeDir returned error: %v", err)
	}
	for _, path := range []string{filepath.Join(root, "bubble"), want} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o700 {
			t.Errorf("%s mode = %04o, want 0700", path, info.Mode().Perm())
		}
	}

	if err := preparePrivateRuntimeDir(want); err != nil {
		t.Fatalf("second preparePrivateRuntimeDir returned error: %v", err)
	}
}

func TestPreparePrivateRuntimeDirRejectsUnsafePaths(t *testing.T) {
	t.Run("insecure root", func(t *testing.T) {
		root := t.TempDir()
		if err := os.Chmod(root, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("XDG_RUNTIME_DIR", root)

		if err := preparePrivateRuntimeDir(privateRuntimeDirPath("tools")); err == nil {
			t.Fatal("preparePrivateRuntimeDir should reject an insecure root")
		}
	})

	t.Run("symlink sandbox directory", func(t *testing.T) {
		root := t.TempDir()
		if err := os.Chmod(root, 0o700); err != nil {
			t.Fatal(err)
		}
		bubbleDir := filepath.Join(root, "bubble")
		if err := os.Mkdir(bubbleDir, 0o700); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(root, "target")
		if err := os.Mkdir(target, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(bubbleDir, "tools")); err != nil {
			t.Fatal(err)
		}
		t.Setenv("XDG_RUNTIME_DIR", root)

		if err := preparePrivateRuntimeDir(privateRuntimeDirPath("tools")); err == nil {
			t.Fatal("preparePrivateRuntimeDir should reject a symlink")
		}
	})
}

func TestMirrorHostPath(t *testing.T) {
	// link -> target, chain -> link, d -> x/y, x/y/rel -> ../next, x/next -> target, next -> file
	base := t.TempDir()
	target := filepath.Join(base, "target")
	if err := errors.Join(os.Mkdir(target, 0o755), os.WriteFile(filepath.Join(base, "file"), nil, 0o600), os.MkdirAll(filepath.Join(base, "x", "y"), 0o755),
		os.Symlink(target, filepath.Join(base, "link")), os.Symlink("link", filepath.Join(base, "chain")), os.Symlink("x/y", filepath.Join(base, "d")),
		os.Symlink("../next", filepath.Join(base, "x", "y", "rel")), os.Symlink(target, filepath.Join(base, "x", "next")), os.Symlink("file", filepath.Join(base, "next"))); err != nil {
		t.Fatal(err)
	}
	t.Chdir(base)
	for _, tc := range []struct {
		name, path string
		want       []string // mounted paths
		wantErr    string
	}{
		{"directory", target, []string{target}, ""},
		{"symlink", filepath.Join(base, "link"), []string{filepath.Join(base, "link")}, ""},
		{"relative symlink", "link", []string{filepath.Join(base, "link")}, ""},
		{"symlink chain", "chain", []string{filepath.Join(base, "chain"), filepath.Join(base, "link")}, ""},
		{"relative symlink in a symlinked directory", "d/rel", []string{filepath.Join(base, "d", "rel"), filepath.Join(base, "x", "next")}, ""},
		{".. after a file", "file/../target", nil, "not a directory"},
		{".. after a missing directory", "missing/../target", nil, "no such file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := mirrorHostPath(tc.path, "--ro-bind")
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("mirrorHostPath(%q) = %q, %v; want error %q", tc.path, got, err, tc.wantErr)
				}
				return
			}
			var want []string
			for _, path := range tc.want {
				want = append(want, "--ro-bind", path, path)
			}
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("mirrorHostPath(%q) = %q, %v; want %q", tc.path, got, err, want)
			}
		})
	}
}

func TestBwrapArgsHostPID(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	config := Config{
		command:  []string{"app"},
		hostPID:  true,
		shareCwd: false,
	}

	args, _, err := config.bwrapArgs()
	if err != nil {
		t.Fatalf("bwrapArgs returned error: %v", err)
	}

	wantPrefix := []string{
		"--unshare-user-try",
		"--unshare-ipc",
		"--unshare-net",
		"--unshare-uts",
		"--unshare-cgroup-try",
		"--die-with-parent",
		"--new-session",
		"--dev",
		"/dev",
		"--proc",
		"/proc",
		"--tmpfs",
		"/tmp",
	}
	if !reflect.DeepEqual(args[:len(wantPrefix)], wantPrefix) {
		t.Errorf("bwrapArgs prefix\n got: %v\nwant: %v", args[:len(wantPrefix)], wantPrefix)
	}

	joined := strings.Join(args, " ")
	if strings.Contains(joined, "--unshare-all") {
		t.Error("host PID mode must not use --unshare-all")
	}
	if strings.Contains(joined, "--unshare-pid") {
		t.Error("host PID mode must not unshare the PID namespace")
	}
}

func TestBwrapArgsPrivateRuntimeIsAuthoritative(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", root)
	t.Setenv("HOME", home)

	config := Config{
		command:           []string{"codex"},
		shareCwd:          false,
		sandboxID:         "tools",
		privateRuntimeDir: true,
		whitelistEnv:      true,
		extraOptions: []ExtraOption{
			bwrapArgOption{
				flag:   "--setenv",
				values: []string{"XDG_RUNTIME_DIR", "/tmp/override"},
			},
		},
	}

	args, _, err := config.bwrapArgs()
	if err != nil {
		t.Fatalf("bwrapArgs returned error: %v", err)
	}

	runtimeDir := filepath.Join(root, "bubble", "tools")
	wantSuffix := []string{
		"--setenv", "BUBBLE_ID", "tools",
		"--bind", runtimeDir, runtimeDir,
		"--setenv", "XDG_RUNTIME_DIR", runtimeDir,
		"--setenv", "BUBBLE_RUNTIME_DIR", runtimeDir,
	}
	if !reflect.DeepEqual(args[len(args)-len(wantSuffix):], wantSuffix) {
		t.Errorf("bwrapArgs suffix\n got: %v\nwant: %v", args[len(args)-len(wantSuffix):], wantSuffix)
	}

	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "--clearenv") {
		t.Error("bwrapArgs should preserve --clearenv")
	}
	if !strings.Contains(joined, "--setenv XDG_RUNTIME_DIR /tmp/override") {
		t.Error("bwrapArgs should preserve the user-provided argument before overriding it")
	}
}

func TestBwrapArgsDenyWrite(t *testing.T) {
	base := t.TempDir()
	store, other := filepath.Join(base, "config", "llm"), filepath.Join(base, "other")
	if err := errors.Join(os.MkdirAll(store, 0o700), os.Mkdir(filepath.Join(store, "sub"), 0o700), os.Mkdir(filepath.Join(base, "sub"), 0o700), os.Mkdir(other, 0o700), os.Mkdir(filepath.Join(base, "runtime"), 0o700),
		os.Symlink(store, filepath.Join(other, "store")), os.Symlink("other", filepath.Join(base, "link")), os.Symlink("config/llm/sub", filepath.Join(base, "deep")),
		os.Symlink("missing", filepath.Join(base, "dangling"))); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", filepath.Join(base, "home"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(base, "runtime"))
	t.Chdir(base)
	dir, err := os.Open(base)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	fd := strconv.Itoa(int(dir.Fd()))
	refused := "would let the sandbox write"
	for _, tc := range []struct {
		name   string
		denied string
		flags  []string
		err    string   // in the error
		want   []string // in the arguments, with descriptors as their paths
	}{
		{"read-only ancestor", store, []string{"-r", base}, "", nil},
		{"writable sibling at its physical path", store, []string{"-w", "link"}, "", []string{"--bind", other, filepath.Join(base, "link")}},
		{"writable ancestor", store, []string{"-w", base}, refused, nil},
		{"writable ancestor of a missing path", filepath.Join(store, "missing", "file"), []string{"-w", store}, refused, nil},
		{"dangling symlink", filepath.Join(base, "dangling", "file"), []string{"-w", other}, "dangling symlink", nil},
		{"writable path", store, []string{"-w", store}, refused, nil},
		{"through a symlink", store, []string{"-w", filepath.Join(other, "store")}, refused, nil},
		{"inside the path", filepath.Join(other, "store"), []string{"-w", filepath.Join(store, "sub")}, refused, nil},
		{"symlink on the way", filepath.Join(other, "store"), []string{"-w", other}, refused + " " + filepath.Join(other, "store"), nil},
		{"symlink further on the way", "link/store/sub", []string{"-w", other}, refused + " " + filepath.Join(other, "store"), nil},
		{".. after a symlink", base + "/deep/../file", []string{"-w", store}, refused, nil},
		{"writable path with .. after a symlink", "deep/../sub", []string{"-w", "deep/../sub"}, refused, nil},
		{"mount with .. after a symlink", other, []string{"-r", "deep/../sub"}, "", []string{"--ro-bind", filepath.Join(store, "sub"), filepath.Join(store, "sub")}},
		{"device", store, []string{"--device", filepath.Join(base, "config")}, refused, nil},
		{"relative bwrap device", store, []string{"--dev-bind", "config", "/x"}, refused, nil},
		{"bwrap device that could be replaced", store, []string{"--dev-bind", "link", "/x"}, "--dev-bind link: a process of yours could replace it in " + base, nil},
		{"bwrap overlay that could be replaced", store, []string{"--overlay", other, other, "/x"}, "could replace it in " + base, nil},
		{"bwrap device with .. after a symlink", store, []string{"--dev-bind-try", "deep/../sub", "/x"}, refused, nil},
		{"bwrap bind", store, []string{"--bind-try", base, "/x"}, refused, nil},
		{"relative bwrap bind", store, []string{"--bind", "config", "/x"}, refused, nil},
		{"missing bwrap bind", store, []string{"--bind-try", "missing", "/x", "--dev-bind-try", "missing", "/y"}, "", nil},
		{"missing required bwrap bind", store, []string{"--bind", "missing", "/x"}, "no such file", nil},
		{"missing required bwrap bind in a dry run", store, []string{"--dry-run", "--bind", "missing", "/x"}, "no such file", nil},
		{"bwrap overlay", store, []string{"--overlay", base, other, "/x"}, refused, nil},
		{"bwrap descriptor", store, []string{"--bind-fd", fd, "/x"}, "--bind-fd " + fd + " " + refused, nil},
		{"descriptor with a leading zero", store, []string{"--bind-fd", "0" + fd, "/x"}, "--bind-fd 0" + fd + " " + refused, nil},
		{"not a descriptor", store, []string{"--bind-fd", "x", "/x"}, "not a descriptor number", nil},
		{"closed descriptor", store, []string{"--bind-fd", "999", "/x"}, "no such file", nil},
		{"value of another option", store, []string{"--setenv", "--bind", base}, "", nil},
		{"unknown option", store, []string{"--unknown"}, "cannot check the Bubblewrap option --unknown", nil},
		{"options from a descriptor", store, []string{"--args", "0"}, "cannot check the Bubblewrap option --args", nil},
		{"fail-open mounts", store, []string{"--not-a-security-boundary"}, "cannot check the Bubblewrap option --not-a-security-boundary", nil},
		{"default devices", "/dev/null", nil, "--dev /dev binds /dev/null, which " + refused, nil},
		{"isolated home", filepath.Join(base, "home"), []string{"-H"}, refused, nil},
		{"private runtime", filepath.Join(base, "runtime"), []string{"-R"}, refused, nil},
		{"planned isolated home", filepath.Join(base, "home"), []string{"--dry-run", "-H"}, refused, nil},
		{"planned private runtime", filepath.Join(base, "runtime", "bubble"), []string{"--dry-run", "-R"}, refused, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var config Config // without the shared cwd
			if err := config.parseArgs(slices.Concat([]string{"--deny-write", tc.denied}, tc.flags, []string{"--", "true"})); err != nil {
				t.Fatal(err)
			}
			args, pinned, err := config.bwrapArgs()
			for _, f := range pinned {
				defer f.Close()
			}
			if err == nil && tc.err != "" || err != nil && (tc.err == "" || !strings.Contains(err.Error(), tc.err)) {
				t.Fatalf("error %v, want %q", err, tc.err)
			}
			var mounts []string // as bwrap would mount them
			for i := 0; i < len(args); i += 1 + bwrapOptions[args[i]].values {
				option := slices.Clone(args[i : i+1+bwrapOptions[args[i]].values])
				switch option[0] {
				case "--bind", "--bind-try":
					t.Errorf("unpinned %q", option)
				case "--bind-fd":
					if option[1] == fd {
						break
					}
					n, _ := strconv.Atoi(option[1])
					if !slices.ContainsFunc(pinned, func(f *os.File) bool { return int(f.Fd()) == n }) {
						t.Errorf("descriptor %s not passed", option[1])
					}
					path, err := descriptorPath(n)
					if err != nil {
						t.Fatal(err)
					}
					option[0], option[1] = "--bind", path
				}
				mounts = append(mounts, option...)
			}
			if slices.Contains(mounts, "missing") {
				t.Errorf("kept a missing source: %q", mounts)
			}
			if !strings.Contains(shellJoin(mounts)+" ", shellJoin(tc.want)+" ") {
				t.Errorf("missing %q in %q", tc.want, mounts)
			}
		})
	}
	for _, flags := range [][]string{{"--unknown"}, {"--args", "0"}, {"--not-a-security-boundary"}} {
		var config Config
		if err := config.parseArgs(slices.Concat(flags, []string{"--", "true"})); err != nil {
			t.Fatal(err)
		}
		if _, _, err := config.bwrapArgs(); err != nil {
			t.Errorf("%q without --deny-write: %v", flags, err)
		}
	}
	for _, dir := range []string{filepath.Join(base, "home"), filepath.Join(base, "runtime", "bubble")} {
		if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("a refused run created %s: %v", dir, err)
		}
	}
	home := Config{command: []string{"true"}, isolatedHome: true, deniedWrites: []string{store}}
	if _, pinned, err := home.bwrapArgs(); err != nil || len(pinned) != 1 {
		t.Errorf("isolated home elsewhere: %v, %v", pinned, err)
	} else {
		pinned[0].Close()
	}
	cwd := Config{shareCwd: true, deniedWrites: []string{store}}
	if _, _, err := cwd.bwrapArgs(); err == nil || !strings.Contains(err.Error(), refused) {
		t.Errorf("shared cwd containing the denied path: %v", err)
	}
	dryRun := Config{dryRun: true, deniedWrites: []string{store}, extraOptions: []ExtraOption{pathRWOption{"link"}}}
	if args, pinned, err := dryRun.bwrapArgs(); err != nil || pinned != nil || !strings.Contains(shellJoin(args), shellJoin([]string{"--bind", other, filepath.Join(base, "link")})) {
		t.Errorf("dry run: %q, %v, %v; want the physical path and no descriptors", args, pinned, err)
	}
}

func TestHeldInPlace(t *testing.T) {
	dir := t.TempDir()
	if err := heldInPlace(filepath.Join(dir, "device")); err == nil || !strings.Contains(err.Error(), "could replace it in "+dir) {
		t.Errorf("a path in your directory: %v", err)
	}
	var root syscall.Stat_t
	if err := syscall.Stat("/", &root); err != nil || int(root.Uid) == os.Getuid() {
		t.Skip("/ is yours, as in some sandboxes")
	}
	c := Config{deniedWrites: []string{dir}, extraOptions: []ExtraOption{pathDeviceOption{"/dev/null"}}}
	if args, _, err := c.bwrapArgs(); err != nil || !strings.Contains(shellJoin(args), "--dev-bind /dev/null /dev/null") {
		t.Errorf("a host device: %q, %v", args, err)
	}
}

func TestDenyWriteArgumentFile(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "options.json")
	if err := os.WriteFile(file, []byte(`["--deny-write", "missing/store", "--deny-write", "link/../store", "--deny-write", "/abs"]`), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &Config{}
	if err := c.parseArgs([]string{"--args-file", file, "--deny-write", "relative", "--", "true"}); err != nil {
		t.Fatal(err)
	}
	if want := []string{filepath.Join(root, "missing", "store"), root + "/link/../store", "/abs", "relative"}; !reflect.DeepEqual(c.deniedWrites, want) {
		t.Errorf("denied writes %q, want %q", c.deniedWrites, want)
	}
}

func TestRunPassesCheckedDescriptors(t *testing.T) {
	// Substitute bwrap to check that it inherits the descriptor of each --bind-fd.
	dir, data := t.TempDir(), t.TempDir()
	script := "#!/bin/sh\nwhile [ \"$1\" != -- ]; do\n" +
		"  if [ \"$1\" = --bind-fd ]; then test \"$(readlink /proc/self/fd/$2)\" = \"$DATA\" || exit 3; found=1; fi\n" +
		"  shift\ndone\ntest -n \"$found\" || exit 4\n"
	if err := os.WriteFile(filepath.Join(dir, "bwrap"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("DATA", data)
	c := &Config{}
	if err := c.parseArgs([]string{"--deny-write", filepath.Join(t.TempDir(), "store"), "-w", data, "--", "true"}); err != nil {
		t.Fatal(err)
	}
	if err := c.Run(); err != nil {
		t.Fatalf("descriptors not passed: %v", err)
	}
}

func TestWithin(t *testing.T) {
	for _, tc := range []struct {
		path, dir string
		want      bool
	}{
		{"/a", "/a", true},
		{"/a/b", "/a", true},
		{"/ab", "/a", false},
		{"/a", "/a/b", false},
		{"/a/..b", "/a", true},
		{"a", "/a", true}, // cannot be compared
	} {
		if got := within(tc.path, tc.dir); got != tc.want {
			t.Errorf("within(%q, %q) = %v, want %v", tc.path, tc.dir, got, tc.want)
		}
	}
}

func TestShellJoin(t *testing.T) {
	got := shellJoin([]string{"bwrap", "--setenv", "FOO", "a b", "it's", "", "/nix/store/x-1.0", "$HOME"})
	want := `bwrap --setenv FOO 'a b' 'it'\''s' '' /nix/store/x-1.0 '$HOME'`
	if got != want {
		t.Errorf("shellJoin\n got: %s\nwant: %s", got, want)
	}
}
