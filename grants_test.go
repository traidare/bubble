package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestGrantFile(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "/cfg")
	sum := sha256.Sum256([]byte("/home/u/p"))
	want := "/cfg/bubble/projects/" + hex.EncodeToString(sum[:]) + ".conf"
	for _, dir := range []string{"/home/u/p", "/home/u/p/", "/home/u//p"} {
		if got := grantFile(dir); got != want {
			t.Errorf("grantFile(%s) = %s, want %s", dir, got, want)
		}
	}
	t.Setenv("XDG_CONFIG_HOME", "relative")
	t.Setenv("HOME", "/home/u")
	if got := grantFile("/p"); !strings.HasPrefix(got, "/home/u/.config/bubble/projects/") {
		t.Errorf("without an absolute XDG_CONFIG_HOME: %s", got)
	}
}

func TestFindGrants(t *testing.T) {
	base := testEnv(t)
	fixture(t, base, "proj/sub/deeper/", "other/", "outside.conf=-r /\n")
	file := grantFile(base + "/proj")
	if err := errors.Join(os.MkdirAll(filepath.Dir(file), 0o700), os.WriteFile(file, []byte("-r ../other\n"), 0o600)); err != nil {
		t.Fatal(err)
	}
	for _, cwd := range []string{base + "/proj", base + "/proj/sub/deeper"} {
		if got, dir, err := findGrants(cwd); err != nil || got != file || dir != base+"/proj" {
			t.Errorf("findGrants(%s) = %s, %s, %v", cwd, got, dir, err)
		}
	}
	if got, dir, err := findGrants(base + "/other"); err != nil || got != "" || dir != "" {
		t.Errorf("findGrants without grants = %q, %q, %v", got, dir, err)
	}
	grants, err := loadGrants(base + "/proj/sub")
	if err != nil || len(grants.mounts) != 1 || grants.mounts[0].source != base+"/proj/../other" {
		t.Errorf("loadGrants = %+v, %v", grants, err)
	}
	// Rather than fall back to the project's grants.
	if err := os.Mkdir(grantFile(base+"/proj/sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, _, err := findGrants(base + "/proj/sub"); err == nil || !strings.Contains(err.Error(), "not a file") {
		t.Errorf("a directory for grants: %v", err)
	}

	// The sandbox can't write the store, but a grants file must not lead out
	// of it in any case.
	otherFile := grantFile(base + "/other")
	if err := os.Symlink(base+"/outside.conf", otherFile); err != nil {
		t.Fatal(err)
	}
	if _, _, err := findGrants(base + "/other"); err == nil || !strings.Contains(err.Error(), "outside") {
		t.Errorf("a grants file outside the store: %v", err)
	}
}

func TestCheckGrants(t *testing.T) {
	base := testEnv(t)
	cfg := testConfig(t, base)
	cfg.Profiles = map[string]Profile{"1": {Mounts: []ConfigMount{{Source: base + "/shared", Target: base + "/other", Mode: "ro"}}}}
	fixture(t, base, "proj/", "other/", "shared/", "link -> other")
	t.Chdir(base + "/proj")
	file := grantFile(base + "/proj")
	for _, tc := range []struct{ text, err string }{
		{"-r ../shared\n--allow-net 192.168.1.50/32\n--host-port 8384\n--env FOO\n", ""},
		{"-r ../missing\n", "no such file"},
		{"-w ../link\n", "resolves to " + base + "/other; grants must name their targets"},
		{"--device ../link\n", "resolves to " + base + "/other; grants must name their targets"},
		{"-r .\n", base + "/proj is mounted twice"},
		{"-w ../xdg\n", "would let the sandbox write bubble's " + base + "/xdg/bubble"},
		{"-w " + base + "/runtime\n", "would let the sandbox write bubble's " + base + "/runtime/bubble"},
		{"--bogus\n", `unknown option "--bogus"`},
		{"--profile 2\n", `unknown profile "2"`},
		// Only profile 1 mounts something else there.
		{"-r ../other\n", base + "/other is mounted twice"},
	} {
		err := checkGrants(cfg, base+"/proj", tc.text, file, base+"/proj")
		if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
			t.Errorf("%q: error %v, want %q", tc.text, err, tc.err)
		}
	}
	if exists(cfg.Home) || exists(base+"/runtime/bubble") {
		t.Errorf("checking grants created directories")
	}
}

func TestEditGrants(t *testing.T) {
	base := testEnv(t)
	cfg := testConfig(t, base)
	fixture(t, base, "proj/", "other/", "editor=#!/bin/sh\ncp \"$1\" \"${0%/*}/seen\"\n[ -z \"$GRANTS\" ] || printf '%s' \"$GRANTS\" > \"$1\"\nexit ${STATUS:-0}\n")
	if err := os.Chmod(base+"/editor", 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("VISUAL", base+"/editor")
	t.Chdir(base + "/proj")
	file := grantFile(base + "/proj")
	for _, tc := range []struct {
		grants string // "" leaves the file as it is
		err    string
		saved  string // "" for no file
	}{
		{"", "", ""}, // the template, which isn't kept
		{"-w ../other\n", "", "-w ../other\n"},
		{"--bogus\n", "Launches refuse " + file, "--bogus\n"},
		{"-r ../other\n", "", "-r ../other\n"},
		{"", "", "-r ../other\n"}, // with a blank $VISUAL, from $EDITOR
	} {
		if tc.saved != "" && tc.grants == "" {
			t.Setenv("VISUAL", " ")
			t.Setenv("EDITOR", base+"/editor")
		}
		t.Setenv("GRANTS", tc.grants)
		status, err := editGrants(cfg)
		saved, _ := os.ReadFile(file)
		if tc.err == "" && (status != 0 || err != nil) || tc.err != "" && (status != 1 || err == nil || !strings.Contains(err.Error(), tc.err)) || string(saved) != tc.saved {
			t.Errorf("%q: status %d, %v, saved %q; want error %q, %q", tc.grants, status, err, saved, tc.err, tc.saved)
		}
	}
	// A project inside another one gets grants of its own, which replace the
	// other's.
	fixture(t, base, "proj/nested/.git/")
	t.Chdir(base + "/proj/nested")
	t.Setenv("GRANTS", "-r ../../other\n")
	_, err := editGrants(cfg)
	seen, _ := os.ReadFile(base + "/seen")
	saved, _ := os.ReadFile(grantFile(base + "/proj/nested"))
	if err != nil || !strings.Contains(string(seen), "use the grants for "+base+"/proj until") || string(saved) != "-r ../../other\n" {
		t.Errorf("grants of a nested project: %v; draft %q, saved %q", err, seen, saved)
	}
	t.Chdir(base + "/proj")

	// A failed edit leaves the grants as they were.
	t.Setenv("GRANTS", "--net none\n")
	t.Setenv("STATUS", "1")
	if _, err := editGrants(cfg); err == nil || !strings.Contains(err.Error(), "the grants stay unchanged") {
		t.Errorf("a failed edit: %v", err)
	}
	if saved, _ := os.ReadFile(file); string(saved) != "-r ../other\n" || exists(file+".draft") {
		t.Errorf("a failed edit left %q, or its draft", saved)
	}
	// An editor named without a path comes from where no process of yours
	// could change it.
	t.Setenv("STATUS", "")
	t.Setenv("VISUAL", "editor")
	t.Setenv("PATH", base)
	if _, err := editGrants(cfg); err == nil || !strings.HasPrefix(err.Error(), "editor is missing from PATH") {
		t.Errorf("an editor from a changeable PATH entry: %v", err)
	}
	lock, err := os.Open(file + ".lock")
	if err == nil {
		defer lock.Close()
		err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX)
	}
	if err != nil {
		t.Fatal(err)
	}
	if _, err := editGrants(cfg); err == nil || !strings.Contains(err.Error(), "another bubble grants is editing it") {
		t.Errorf("a concurrent edit: %v", err)
	}
}
