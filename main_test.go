package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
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
	if _, err := c.bwrapArgs(); err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("expected mount failure, got %v", err)
	}
}

func TestDryRunDoesNotCreateDirectories(t *testing.T) {
	home := filepath.Join(t.TempDir(), "absent-home")
	runtime := filepath.Join(t.TempDir(), "absent-runtime")
	t.Setenv("HOME", home)
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	c := &Config{command: []string{"true"}, sandboxID: "dry", dryRun: true, isolatedHome: true, privateRuntimeDir: true}
	if _, err := c.bwrapArgs(); err != nil {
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

	tests := []struct {
		name        string
		cwd         string
		mountArgs   []string
		logicalBind bool
	}{
		{"symlink in mounted dir", memories, []string{"--ro-bind", src, src}, false},
		{"below symlink in mounted dir", filepath.Join(memories, "sub"), []string{"--ro-bind", src, src}, false},
		{"symlink in mounted root", memories, []string{"--ro-bind", "/", "/"}, false},
		{"mount from other path", memories, []string{"--bind", base, src}, true},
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

func TestSymlinkBindArgs(t *testing.T) {
	// Create a symlink: base/link -> base/target
	base := t.TempDir()
	target := filepath.Join(base, "target")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	got := symlinkBindArgs(link, "--ro-bind")
	want := []string{"--ro-bind", link, link}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("symlinkBindArgs(%q, --ro-bind)\n got: %v\nwant: %v", link, got, want)
	}
}

func TestSymlinkBindArgs_NotASymlink(t *testing.T) {
	dir := t.TempDir()
	got := symlinkBindArgs(dir, "--ro-bind")
	if len(got) != 0 {
		t.Errorf("symlinkBindArgs on real dir should return nil, got: %v", got)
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

	got, err := preparePrivateRuntimeDir("tools")
	if err != nil {
		t.Fatalf("preparePrivateRuntimeDir returned error: %v", err)
	}

	want := filepath.Join(root, "bubble", "tools")
	if got != want {
		t.Errorf("preparePrivateRuntimeDir() = %q, want %q", got, want)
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

	again, err := preparePrivateRuntimeDir("tools")
	if err != nil {
		t.Fatalf("second preparePrivateRuntimeDir returned error: %v", err)
	}
	if again != got {
		t.Errorf("runtime path changed: %q != %q", again, got)
	}
}

func TestPreparePrivateRuntimeDirRejectsUnsafePaths(t *testing.T) {
	t.Run("insecure root", func(t *testing.T) {
		root := t.TempDir()
		if err := os.Chmod(root, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("XDG_RUNTIME_DIR", root)

		if _, err := preparePrivateRuntimeDir("tools"); err == nil {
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

		if _, err := preparePrivateRuntimeDir("tools"); err == nil {
			t.Fatal("preparePrivateRuntimeDir should reject a symlink")
		}
	})
}

func TestMirrorHostPath(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "target")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	got, err := mirrorHostPath(link, "--ro-bind")
	if err != nil {
		t.Fatalf("mirrorHostPath(%q) returned error: %v", link, err)
	}

	// symlinkBindArgs binds the symlink, then mirrorHostPath appends the Abs path
	// (Abs does not resolve symlinks, so the second entry is the same path).
	want := []string{"--ro-bind", link, link, "--ro-bind", link, link}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("mirrorHostPath(%q)\n got: %v\nwant: %v", link, got, want)
	}
}

func TestValidatePath(t *testing.T) {
	dir := t.TempDir()

	if err := validatePath(dir); err != nil {
		t.Errorf("validatePath(%q) should succeed, got: %v", dir, err)
	}

	if err := validatePath("/nonexistent/path"); err == nil {
		t.Error("validatePath on nonexistent path should return error")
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

	args, err := config.bwrapArgs()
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

	args, err := config.bwrapArgs()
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

func TestShellJoin(t *testing.T) {
	got := shellJoin([]string{"bwrap", "--setenv", "FOO", "a b", "it's", "", "/nix/store/x-1.0", "$HOME"})
	want := `bwrap --setenv FOO 'a b' 'it'\''s' '' /nix/store/x-1.0 '$HOME'`
	if got != want {
		t.Errorf("shellJoin\n got: %s\nwant: %s", got, want)
	}
}
