package main

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestCwdBindArgs_NoSymlinks(t *testing.T) {
	dir := t.TempDir()

	got, err := cwdBindArgs(dir)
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
	got, err := cwdBindArgs(cwdViaSymlink)
	if err != nil {
		t.Fatalf("cwdBindArgs(%q) returned error: %v", cwdViaSymlink, err)
	}

	// Should resolve to the real path, not try to preserve the symlink path.
	want := []string{"--bind", realDir, realDir, "--chdir", realDir}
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
	got, err := cwdBindArgs(cwdViaChain)
	if err != nil {
		t.Fatalf("cwdBindArgs(%q) returned error: %v", cwdViaChain, err)
	}

	want := []string{"--bind", realDir, realDir, "--chdir", realDir}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("cwdBindArgs(%q)\n got: %v\nwant: %v", cwdViaChain, got, want)
	}
}

func TestCwdBindArgs_NonexistentPath(t *testing.T) {
	_, err := cwdBindArgs("/nonexistent/path/that/does/not/exist")
	if err == nil {
		t.Error("cwdBindArgs on nonexistent path should return error")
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
	if config.isolatedHomePath != "" {
		t.Errorf("isolatedPath should be empty for default home, got %q", config.isolatedHomePath)
	}
	if !reflect.DeepEqual(config.command, []string{"app"}) {
		t.Errorf("command\n got: %v\nwant: %v", config.command, []string{"app"})
	}
}

func TestParseArgs_IsolatedHomeCustomPath(t *testing.T) {
	var config Config
	if err := config.parseArgs([]string{"-H", "/tmp/shared-home", "--", "app"}); err != nil {
		t.Fatalf("parseArgs returned error: %v", err)
	}

	if !config.isolatedHome {
		t.Fatal("parseArgs did not enable isolated home")
	}
	if config.isolatedHomePath != "/tmp/shared-home" {
		t.Errorf("isolatedPath = %q, want /tmp/shared-home", config.isolatedHomePath)
	}
	if !reflect.DeepEqual(config.command, []string{"app"}) {
		t.Errorf("command\n got: %v\nwant: %v", config.command, []string{"app"})
	}
}

func TestParseArgs_IsolatedHomeCustomRelativePathWithSeparator(t *testing.T) {
	var config Config
	if err := config.parseArgs([]string{"-H", "shared-home", "--", "app"}); err != nil {
		t.Fatalf("parseArgs returned error: %v", err)
	}

	if config.isolatedHomePath != "shared-home" {
		t.Errorf("isolatedPath = %q, want shared-home", config.isolatedHomePath)
	}
	if !reflect.DeepEqual(config.command, []string{"app"}) {
		t.Errorf("command\n got: %v\nwant: %v", config.command, []string{"app"})
	}
}

func TestParseArgs_IsolatedHomeCommandWithoutSeparator(t *testing.T) {
	var config Config
	if err := config.parseArgs([]string{"-H", "app", "--yolo"}); err != nil {
		t.Fatalf("parseArgs returned error: %v", err)
	}

	if config.isolatedHomePath != "" {
		t.Errorf("isolatedPath should be empty for command token, got %q", config.isolatedHomePath)
	}
	if !reflect.DeepEqual(config.command, []string{"app", "--yolo"}) {
		t.Errorf("command\n got: %v\nwant: %v", config.command, []string{"app", "--yolo"})
	}
}

func TestIsolatedHomePathDefault(t *testing.T) {
	got, err := isolatedHomePath("/home/user", "/nix/store/hash-app/bin/app", "")
	if err != nil {
		t.Fatalf("isolatedHomePath returned error: %v", err)
	}

	want := "/home/user/.var/app/internal.bubble.app"
	if got != want {
		t.Errorf("isolatedHomePath() = %q, want %q", got, want)
	}
}

func TestIsolatedHomePathCustomExpandsTilde(t *testing.T) {
	got, err := isolatedHomePath("/home/user", "app", "~/shared-home")
	if err != nil {
		t.Fatalf("isolatedHomePath returned error: %v", err)
	}

	want := "/home/user/shared-home"
	if got != want {
		t.Errorf("isolatedHomePath() = %q, want %q", got, want)
	}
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
