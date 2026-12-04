package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestSessionMode(t *testing.T) {
	yes, no := true, false
	programs := []string{"claude", "codex", "hcom"}
	for _, tc := range []struct {
		command          string
		session          *bool
		inTmux, terminal bool
		want             bool
	}{
		{"claude", nil, false, true, true},
		{"/nix/store/x-claude/bin/claude -p hi", nil, false, true, true},
		{"claude", nil, false, false, false},
		{"claude", nil, true, true, false},
		{"codex -C review", nil, false, true, true},
		{"hcom 2 claude", nil, true, true, true},
		{"bash", nil, false, true, false},
		{"bash", &yes, true, false, true},
		{"claude", &no, false, true, false},
	} {
		o := &options{command: strings.Fields(tc.command), session: tc.session}
		if got := sessionMode(o, programs, tc.inTmux, tc.terminal); got != tc.want {
			t.Errorf("%q (session %v, tmux %v, terminal %v) = %v", tc.command, tc.session, tc.inTmux, tc.terminal, got)
		}
	}
}

func TestTmuxArguments(t *testing.T) {
	got := tmuxArguments([]string{"sh", "-c", "a;", ";", `b\;`, "c;d"})
	if want := []string{"sh", "-c", `a\;`, `\;`, `b\\;`, "c;d"}; !reflect.DeepEqual(got, want) {
		t.Errorf("tmuxArguments = %q, want %q", got, want)
	}
}

func TestPrivateDir(t *testing.T) {
	base := tempDir(t)
	fixture(t, base, "open/", "file", "link -> private")
	if err := os.Chmod(base+"/open", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := privateDir(base+"/private", true); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(base + "/private"); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("created %v, %v", info, err)
	}
	for _, tc := range []struct {
		path   string
		create bool
		ok     bool
	}{
		{"private", false, true},
		{"missing", false, false},
		{"open", true, false},
		{"file", true, false},
		{"link", true, false},
	} {
		if err := privateDir(base+"/"+tc.path, tc.create); (err == nil) != tc.ok {
			t.Errorf("privateDir(%s, %v) = %v", tc.path, tc.create, err)
		}
	}
}

func TestPrepareRuntime(t *testing.T) {
	base := testEnv(t)
	if err := prepareRuntime(runtimeBase("x")); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"bubble", "bubble/x"} {
		if info, err := os.Stat(base + "/runtime/" + dir); err != nil || info.Mode().Perm() != 0o700 {
			t.Errorf("%s: %v, %v", dir, info, err)
		}
	}
	if err := os.Chmod(base+"/runtime", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := prepareRuntime(runtimeBase("x")); err == nil {
		t.Errorf("accepted a runtime directory that others can read")
	}
}

func TestListSessions(t *testing.T) {
	testEnv(t)
	base := runtimeBase("test")
	if sessions, err := listSessions(base); err != nil || sessions != nil {
		t.Errorf("without sessions: %v, %v", sessions, err)
	}
	if err := prepareRuntime(base); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	start := func(id string, started time.Time, attachable bool) *os.File {
		t.Helper()
		lock, err := createLock(base, id)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { lock.Close() })
		if err := os.Mkdir(sessionFile(base, id, "run"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := writeSessionInfo(base, sessionInfo{ID: id, Started: started, Attachable: attachable, Command: []string{"x"}}); err != nil {
			t.Fatal(err)
		}
		return lock
	}
	ids := func(sessions []sessionInfo) []string {
		var ids []string
		for _, s := range sessions {
			ids = append(ids, s.ID)
		}
		return ids
	}
	a := start("aaaaaaaaaaaa", now, true)
	start("bbbbbbbbbbbb", now.Add(-time.Hour), false)
	start("cccccccccccc", now, true).Close() // ended without removing its files
	launching, err := createLock(base, "dddddddddddd")
	if err != nil {
		t.Fatal(err)
	}
	defer launching.Close()
	// A launch that failed long ago, and one that may still be launching.
	old := now.Add(-2 * orphanAge)
	fixture(t, base, "eeeeeeeeeeee/lock", "999999999999/lock", "notes.txt")
	if err := os.Chtimes(base+"/eeeeeeeeeeee", old, old); err != nil {
		t.Fatal(err)
	}
	// A description that doesn't match its name.
	start("777777777777", now, true)
	if err := os.WriteFile(sessionFile(base, "777777777777", "info.json"), []byte(`{"id": "aaaaaaaaaaaa"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	sessions, err := listSessions(base)
	if err != nil || !reflect.DeepEqual(ids(sessions), []string{"bbbbbbbbbbbb", "aaaaaaaaaaaa"}) {
		t.Errorf("listSessions = %q, %v", ids(sessions), err)
	}
	for path, want := range map[string]bool{
		"cccccccccccc": false, "dddddddddddd/lock": true, "eeeeeeeeeeee": false, "999999999999/lock": true,
		"notes.txt": true, "777777777777/info.json": true,
	} {
		if exists(filepath.Join(base, path)) != want {
			t.Errorf("%s exists: %v", path, !want)
		}
	}

	for _, tc := range []struct{ id, want, err string }{
		{"", "aaaaaaaaaaaa", ""},
		{"bbbbbbbbbbbb", "bbbbbbbbbbbb", ""},
		{"x", "", "not a session ID"},
		{"cccccccccccc", "", "session cccccccccccc is not running"},
	} {
		s, err := findSession(base, tc.id)
		if s.ID != tc.want || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
			t.Errorf("findSession(%q) = %s, %v", tc.id, s.ID, err)
		}
	}
	start("888888888888", now, true)
	if _, err := findSession(base, ""); err == nil || !strings.Contains(err.Error(), "name one") {
		t.Errorf("findSession with two sessions: %v", err)
	}
	a.Close()
	removeSession(base, "888888888888")
	if _, err := findSession(base, ""); err == nil || !strings.Contains(err.Error(), "no session is running") {
		t.Errorf("findSession without sessions: %v", err)
	}
}

func TestStopSession(t *testing.T) {
	testEnv(t)
	cfg := &Config{ID: "test"}
	base := runtimeBase(cfg.ID)
	if err := prepareRuntime(base); err != nil {
		t.Fatal(err)
	}
	lock, err := createLock(base, "aaaaaaaaaaaa")
	if err != nil {
		t.Fatal(err)
	}
	// A supervisor that SIGTERM ends before it can remove the session's files,
	// as during its startup.
	supervisor := exec.Command("sleep", "60")
	supervisor.ExtraFiles = []*os.File{lock}
	err = supervisor.Start()
	lock.Close()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		supervisor.Process.Kill()
		supervisor.Wait()
	}()
	pid := supervisor.Process.Pid
	if err := writeSessionInfo(base, sessionInfo{ID: "aaaaaaaaaaaa", PID: pid, PIDStart: processStart(pid)}); err != nil {
		t.Fatal(err)
	}
	if err := stopSession(cfg, "aaaaaaaaaaaa"); err != nil || exists(filepath.Join(base, "aaaaaaaaaaaa")) {
		t.Errorf("stopSession: %v, or it left the session's files", err)
	}
}

func TestProcessStart(t *testing.T) {
	start := processStart(os.Getpid())
	if start == "" || strings.Trim(start, "0123456789") != "" || processStart(os.Getpid()) != start {
		t.Errorf("processStart = %q", start)
	}
	if got := processStart(1 << 30); got != "" {
		t.Errorf("processStart of no process = %q", got)
	}
	cmd := exec.Command("true")
	if err := cmd.Start(); err != nil {
		t.Skip(err)
	}
	defer cmd.Wait()
	for deadline := time.Now().Add(5 * time.Second); processStart(cmd.Process.Pid) != ""; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("processStart of a zombie = %q", processStart(cmd.Process.Pid))
		}
	}
}

func TestOneLine(t *testing.T) {
	if got, want := oneLine("sh -c 'a\tb\nc' \x1b[31m é"), `sh -c 'a\tb\nc' \x1b[31m é`; got != want {
		t.Errorf("oneLine = %s, want %s", got, want)
	}
}
