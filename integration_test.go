package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// TestMain lets integration tests run the test binary as bubble.
func TestMain(m *testing.M) {
	if os.Getenv("BUBBLE_TEST_RUN") == "1" {
		// Inside a sandbox, such as an agent's, / may be yours, so that no
		// program in PATH would count as fixed.
		if changeable("/") {
			toolPath = os.Getenv("PATH")
		}
		os.Exit(run(os.Args[1:]))
	}
	os.Exit(m.Run())
}

// sandbox launches the test binary as bubble, with a configuration and
// directories of its own, from proj/, a repo.
type sandbox struct {
	t    *testing.T
	base string
	self string
	env  []string
}

func newSandbox(t *testing.T, tools ...string) *sandbox {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test")
	}
	for _, tool := range append([]string{"bwrap", "sh"}, tools...) {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is missing", tool)
		}
	}
	if out, err := exec.Command("bwrap", "--unshare-all", "--ro-bind", "/", "/", "true").CombinedOutput(); err != nil {
		t.Skipf("bwrap doesn't work here: %v: %s", err, out)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	base := tempDir(t)
	for _, dir := range []string{"home", "xdg", "runtime"} {
		if err := os.Mkdir(filepath.Join(base, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	fixture(t, base, "proj/.git/", "proj/data-link -> ../data", "data/f=granted\n")
	config, err := json.Marshal(map[string]any{
		"id":      "test",
		"home":    base + "/sandbox-home",
		"env":     map[string]any{"set": map[string]string{"BUBBLE_TEST_RUN": "1"}},
		"network": map[string]any{"mode": "none"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(base+"/config.json", config, 0o600); err != nil {
		t.Fatal(err)
	}
	s := &sandbox{t: t, base: base, self: self, env: []string{
		"PATH=" + os.Getenv("PATH"), "NIX_PROFILES=" + os.Getenv("NIX_PROFILES"), "TERM=xterm-256color",
		"HOME=" + base + "/home", "XDG_CONFIG_HOME=" + base + "/xdg", "XDG_RUNTIME_DIR=" + base + "/runtime",
		"BUBBLE_CONFIG=" + base + "/config.json", "BUBBLE_TEST_RUN=1", "SECRET_TOKEN=hunter2",
	}}
	if dirs := os.Getenv("TERMINFO_DIRS"); dirs != "" {
		s.env = append(s.env, "TERMINFO_DIRS="+dirs)
	}
	t.Cleanup(s.stopAll)
	return s
}

func (s *sandbox) command(args ...string) *exec.Cmd {
	cmd := exec.Command(s.self, args...)
	cmd.Env, cmd.Dir = s.env, s.base+"/proj"
	return cmd
}

// sessions returns the lines of bubble ls.
func (s *sandbox) sessions() []string {
	s.t.Helper()
	out, err := s.command("ls").Output()
	if err != nil {
		s.t.Fatalf("bubble ls: %v", err)
	}
	if text := strings.TrimSpace(string(out)); text != "" {
		return strings.Split(text, "\n")
	}
	return nil
}

// stopAll stops what a failed test left running.
func (s *sandbox) stopAll() {
	out, _ := s.command("ls").Output()
	for line := range strings.Lines(string(out)) {
		if id, _, ok := strings.Cut(line, "\t"); ok {
			_ = s.command("stop", id).Run()
		}
	}
}

// checkCleanedUp fails if a sandbox left files in the runtime directory.
func (s *sandbox) checkCleanedUp() {
	s.t.Helper()
	if entries, err := os.ReadDir(filepath.Join(s.base, "runtime/bubble/test")); err != nil || len(entries) > 0 {
		s.t.Errorf("the runtime directory holds %v (%v)", entries, err)
	}
}

func exitCode(err error) int {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	if err != nil {
		return -1
	}
	return 0
}

func TestLaunch(t *testing.T) {
	s := newSandbox(t)
	script := `echo "home=$HOME token=${SECRET_TOKEN-unset} id=$BUBBLE_ID"; pwd
echo "bwrap's environment: [$(tr '\0' ' ' < /proc/1/environ)]"
echo x > file && echo wrote
read -r marker < /run/bubble; [ "$marker" = "$BUBBLE_SESSION" ] && echo marked
cat data-link/f
[ "$1" = "$(printf '\377')" ] && echo "bytes kept"
exit 3`
	out, err := s.command("--no-session", "-r", "data-link", "--", "sh", "-c", script, "sh", "\xff").Output()
	if exitCode(err) != 3 {
		t.Errorf("status %v, want 3", err)
	}
	for _, want := range []string{
		"home=" + s.base + "/home token=unset id=test\n" + s.base + "/proj\n", "bwrap's environment: []\n", "wrote\n",
		"marked\n", "granted\n", "bytes kept\n",
	} {
		if !strings.Contains(string(out), want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if data, err := os.ReadFile(s.base + "/proj/file"); err != nil || string(data) != "x\n" {
		t.Errorf("project file: %q, %v", data, err)
	}
	s.checkCleanedUp()

	// Errors before the sandbox starts.
	for _, tc := range []struct {
		args   []string
		status int
		err    string
	}{
		{[]string{"--", "true", "x"}, 0, ""},
		{[]string{"-w", "missing", "--", "true"}, 1, "no such file"},
		{[]string{"--bogus", "--", "true"}, 2, "unknown option"},
		{[]string{"--", "no-such-program"}, 1, ""},
		{[]string{"stop"}, 2, "unexpected arguments"},
	} {
		var stderr bytes.Buffer
		cmd := s.command(tc.args...)
		cmd.Stderr = &stderr
		if err := cmd.Run(); exitCode(err) != tc.status || !strings.Contains(stderr.String(), tc.err) {
			t.Errorf("%q: %v, %s", tc.args, err, stderr.String())
		}
	}
	s.checkCleanedUp()
}

func TestInsideSandbox(t *testing.T) {
	s := newSandbox(t)
	self := shellJoin([]string{s.self})
	script := self + ` -- true; echo "status $?"
` + self + ` ls; echo "status $?"
printf '#!/bin/sh\necho exec\n' > cmd && chmod +x cmd && PATH=. ` + self + ` __exec cmd`
	out, err := s.command("--no-session", "-r", s.self, "--", "sh", "-c", script).CombinedOutput()
	refused := "bubble: bubble only runs on the host, outside the sandbox\nstatus 1\n"
	if want := refused + refused + "exec\n"; err != nil || string(out) != want {
		t.Errorf("output %q, %v; want %q", out, err, want)
	}
}

func TestStop(t *testing.T) {
	s := newSandbox(t)
	cmd := s.command("--no-session", "--", "sh", "-c", "echo ready; exec sleep 60")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line := make([]byte, 6)
	if _, err := io.ReadFull(stdout, line); err != nil || string(line) != "ready\n" {
		t.Fatalf("read %q, %v", line, err)
	}
	out, err := s.command("ls").Output()
	fields := strings.Split(strings.TrimSpace(string(out)), "\t")
	if err != nil || len(fields) != 6 || fields[2] != "direct" || fields[3] != "none" || fields[4] != s.base+"/proj" || fields[5] != "sh -c 'echo ready; exec sleep 60'" {
		t.Fatalf("bubble ls: %q, %v", out, err)
	}
	if out, err := s.command("attach").CombinedOutput(); err == nil || !strings.Contains(string(out), "no session is running") {
		t.Errorf("attach to a direct launch: %s, %v", out, err)
	}
	if out, err := s.command("stop", fields[0]).CombinedOutput(); err != nil || string(out) != "Stopped "+fields[0]+".\n" {
		t.Errorf("bubble stop: %s, %v", out, err)
	}
	if err := cmd.Wait(); exitCode(err) != 128+int(syscall.SIGTERM) {
		t.Errorf("stopped launch: %v", err)
	}
	if lines := s.sessions(); len(lines) > 0 {
		t.Errorf("sessions after stop: %q", lines)
	}
	s.checkCleanedUp()
}

// listenLoopback accepts a connection on the host's loopback, and returns its
// port and what the connection sends.
func listenLoopback(t *testing.T) (int, <-chan string) {
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	received := make(chan string, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		data, _ := io.ReadAll(conn)
		received <- string(data)
	}()
	return listener.Addr().(*net.TCPAddr).Port, received
}

func TestInternet(t *testing.T) {
	s := newSandbox(t, "pasta", "nft", "bash")
	host, err := os.ReadFile("/etc/resolv.conf")
	if err == nil {
		_, _, err = sandboxResolvConf(host)
	}
	if err != nil {
		t.Skipf("no IPv4 nameserver: %v", err)
	}
	port, received := listenLoopback(t)
	script := `read -r line < /etc/resolv.conf; echo "$line"
start=$SECONDS
for address in 10.0.2.2 192.168.0.1 172.16.0.1 169.254.169.254 100.64.0.1 127.0.0.1; do
	(exec 3<>/dev/tcp/$address/9) 2>/dev/null && echo "open $address" || echo "closed $address"
done
echo "took $((SECONDS - start))"
(exec 3<>/dev/tcp/127.0.0.1/` + strconv.Itoa(port) + ` && echo hello >&3) 2>/dev/null && echo forwarded || echo "not forwarded"`
	for _, forward := range []bool{false, true} {
		args := []string{"--net", "internet", "--no-session", "--", "bash", "-c", script}
		if forward {
			args = append([]string{"--host-port", strconv.Itoa(port)}, args...)
		}
		out, err := s.command(args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		want := "nameserver 10.0.2.3\nclosed 10.0.2.2\nclosed 192.168.0.1\nclosed 172.16.0.1\nclosed 169.254.169.254\nclosed 100.64.0.1\nclosed 127.0.0.1\n"
		if !strings.HasPrefix(string(out), want) {
			t.Errorf("output %s, want it to start with %s", out, want)
		}
		if took := strings.Contains(string(out), "took 0\n") || strings.Contains(string(out), "took 1\n"); !took {
			t.Errorf("blocked connections took long: %s", out)
		}
		if forwarded := strings.Contains(string(out), "\nforwarded\n"); forwarded != forward {
			t.Errorf("--host-port %v: %s", forward, out)
		}
	}
	select {
	case data := <-received:
		if data != "hello\n" {
			t.Errorf("the host received %q", data)
		}
	case <-time.After(5 * time.Second):
		t.Errorf("the host received nothing")
	}
	s.checkCleanedUp()
}

// terminal runs bubble in a terminal that script provides.
type terminal struct {
	t     *testing.T
	cmd   *exec.Cmd
	stdin io.WriteCloser
	mu    sync.Mutex
	out   bytes.Buffer
	done  chan struct{}
	err   error
}

func (s *sandbox) terminal(args ...string) *terminal {
	s.t.Helper()
	// tmux needs a terminal size, which script doesn't set without one.
	command := "stty rows 30 cols 100 && exec " + shellJoin(append([]string{s.self}, args...))
	term := &terminal{t: s.t, cmd: exec.Command("script", "-qfec", command, "/dev/null"), done: make(chan struct{})}
	term.cmd.Env, term.cmd.Dir = s.env, s.base+"/proj"
	term.cmd.Stdout, term.cmd.Stderr = term, term
	var err error
	if term.stdin, err = term.cmd.StdinPipe(); err != nil {
		s.t.Fatal(err)
	}
	if err := term.cmd.Start(); err != nil {
		s.t.Fatal(err)
	}
	go func() {
		term.err = term.cmd.Wait()
		close(term.done)
	}()
	s.t.Cleanup(func() {
		select {
		case <-term.done:
		default:
			_ = term.cmd.Process.Kill()
			<-term.done
		}
	})
	return term
}

func (term *terminal) Write(data []byte) (int, error) {
	term.mu.Lock()
	defer term.mu.Unlock()
	return term.out.Write(data)
}

func (term *terminal) output() string {
	term.mu.Lock()
	defer term.mu.Unlock()
	return term.out.String()
}

func (term *terminal) waitFor(text string) {
	term.t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !strings.Contains(term.output(), text); time.Sleep(50 * time.Millisecond) {
		select {
		case <-term.done:
			if !strings.Contains(term.output(), text) {
				term.t.Fatalf("exited (%v) without %q:\n%q", term.err, text, term.output())
			}
		default:
		}
		if time.Now().After(deadline) {
			term.t.Fatalf("timed out waiting for %q:\n%q", text, term.output())
		}
	}
}

func (term *terminal) send(keys string) {
	term.t.Helper()
	if _, err := io.WriteString(term.stdin, keys); err != nil {
		term.t.Fatal(err)
	}
}

func (term *terminal) wait() int {
	term.t.Helper()
	select {
	case <-term.done:
	case <-time.After(30 * time.Second):
		term.t.Fatalf("timed out waiting for the end:\n%q", term.output())
	}
	return exitCode(term.err)
}

func TestSession(t *testing.T) {
	s := newSandbox(t, "dtach", "tmux", "script", "stty")
	term := s.terminal("--session", "--", "sh", "-c", "echo started-$((6 * 7)); read -r line; echo got-$line; sleep 1")
	term.waitFor("started-42")
	term.send("\x1c") // Ctrl-\ detaches
	term.waitFor("is still running; reattach with: bubble attach ")
	if status := term.wait(); status != 0 {
		t.Errorf("detached launch: status %d:\n%q", status, term.output())
	}
	out, err := s.command("ls").Output()
	if fields := strings.Split(string(out), "\t"); err != nil || len(fields) != 6 || fields[2] != "session" {
		t.Fatalf("bubble ls: %q, %v", out, err)
	}
	if out, err := s.command("attach").CombinedOutput(); err == nil || !strings.Contains(string(out), "needs a terminal") {
		t.Errorf("attach without a terminal: %s, %v", out, err)
	}

	term = s.terminal("attach")
	term.waitFor("started-42")
	term.send("hello\r")
	term.waitFor("got-hello")
	term.waitFor(" ended.")
	if status := term.wait(); status != 0 {
		t.Errorf("attach: status %d:\n%q", status, term.output())
	}
	if lines := s.sessions(); len(lines) > 0 {
		t.Errorf("sessions after the end: %q", lines)
	}
	s.checkCleanedUp()

	// A command may end before the launcher attaches.
	term = s.terminal("--session", "--", "true")
	term.waitFor(" ended.")
	if status := term.wait(); status != 0 {
		t.Errorf("a short session: status %d:\n%q", status, term.output())
	}

	// The attached launch exits with the command's status, once you close its
	// failed pane.
	term = s.terminal("--session", "--", "sh", "-c", "echo failing-$((6 * 7)); read -r line; exit 7")
	term.waitFor("failing-42")
	term.send("x\r")
	term.waitFor("[dead]")
	term.send("\x02x")
	term.waitFor("(y/n)")
	term.send("y")
	term.waitFor(" ended.")
	if status := term.wait(); status != 7 {
		t.Errorf("a failed command: status %d:\n%q", status, term.output())
	}

	// Without a terminal, even without TERM, the session starts in the
	// background, and a terminal attaches later.
	cmd := s.command("--session", "--", "sh", "-c", "echo ran-$((6 * 7)); read -r line; echo got-$line; sleep 1")
	cmd.Env = slices.DeleteFunc(slices.Clone(s.env), func(v string) bool { return strings.HasPrefix(v, "TERM=") })
	if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "attach from a terminal with: bubble attach ") {
		t.Fatalf("a launch without a terminal: %s, %v", out, err)
	}
	term = s.terminal("attach")
	term.waitFor("ran-42")
	term.send("bye\r")
	term.waitFor("got-bye")
	term.waitFor(" ended.")
	if status := term.wait(); status != 0 {
		t.Errorf("attach to a background session: status %d:\n%q", status, term.output())
	}
	s.checkCleanedUp()
}
