package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// Keep tmux clients inside the sandbox because a server can make them run
// commands or open files. The host relays terminal bytes through dtach.
const (
	socketName  = "bubble.sock"
	tmuxSocket  = "/tmp/bubble-tmux.sock"
	tmuxSession = "agent"
)

func sessionMode(o *options, programs []string, inTmux, terminal bool) bool {
	if o.session != nil {
		return *o.session
	}
	program := filepath.Base(o.command[0])
	if !terminal || !slices.Contains(programs, program) {
		return false
	}
	// hcom still needs a sandbox session to open its agents' panes.
	return !inTmux || program == "hcom"
}

func (p *plan) planSession() error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	dtach, err := lookTool("dtach")
	if err != nil {
		return err
	}
	tmux := p.cfg.Session.Tmux
	if tmux == "" {
		if tmux, err = lookTool("tmux"); err != nil {
			return err
		}
	}
	tools := []string{self, dtach, tmux}
	for i, tool := range tools {
		if tools[i], err = filepath.EvalSymlinks(tool); err != nil {
			return err
		}
		if !slices.ContainsFunc(systemPaths, func(dir string) bool { return within(tools[i], dir) }) {
			p.tools = append(p.tools, tools[i])
		}
	}
	p.dtach = tools[1]
	// tmux starts at the launching terminal's size, which the agent sees first.
	size := "-"
	if rows, cols := terminalSize(1); rows > 0 && cols > 0 {
		size = fmt.Sprintf("%dx%d", cols, rows)
	}
	p.command = slices.Concat([]string{tools[0], "__session", tools[1], tools[2], size, "--"}, p.command)
	return nil
}

// Offer a fresh dtach socket for each attachment while tmux is running.
func sessionLoop(args []string) int {
	if len(args) < 5 || args[3] != "--" {
		fmt.Fprintln(os.Stderr, "bubble: usage: __session DTACH TMUX SIZE -- COMMAND...")
		return 2
	}
	dtach, tmux, size, command := args[0], args[1], args[2], args[4:]
	self, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, "bubble: "+err.Error())
		return 1
	}
	// The default death banner scrolls short startup errors off screen.
	start := []string{
		"-S", tmuxSocket,
		"set-option", "-g", "exit-empty", "off", ";", // to keep @status
		"set-window-option", "-g", "remain-on-exit", "failed", ";",
		"set-window-option", "-g", "remain-on-exit-format", "", ";",
		"bind-key", "-n", `C-\`, "detach-client", ";",
		"new-session", "-d", "-s", tmuxSession,
	}
	if cols, rows, ok := strings.Cut(size, "x"); ok {
		start = append(start, "-x", cols, "-y", rows)
	}
	// tmux would run a single argument as shell code.
	start = slices.Concat(start, []string{"--", self, "__exec"}, tmuxArguments(command), []string{";",
		"set-hook", "-p", "-t", tmuxSession, "pane-died",
		"set-option -gF @status '#{?pane_dead_signal,#{e|+|:128,#{pane_dead_signal}},#{pane_dead_status}}'",
	})
	cmd := exec.Command(tmux, start...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return exitStatus(err)
	}
	socket := filepath.Join(sandboxRuntimeDir(), socketName)
	for hasSession(tmux) {
		offer := exec.Command(dtach, "-N", socket, "--", self, "__client", socket, tmux)
		offer.Stdout, offer.Stderr = os.Stdout, os.Stderr
		if exitStatus(offer.Run()) != 0 {
			time.Sleep(time.Second)
		}
	}
	// The command's pane stays after it fails, and records its status as it
	// dies. The sandbox ends the tmux server as this returns.
	status, err := exec.Command(tmux, "-S", tmuxSocket, "show-options", "-gqv", "@status").Output()
	if err != nil {
		return 1
	}
	code, _ := strconv.Atoi(strings.TrimSpace(string(status)))
	return code
}

// Wait for dtach to relay a terminal size before attaching the tmux client.
func sessionClient(args []string) int {
	if len(args) != 2 {
		fmt.Fprintln(os.Stderr, "bubble: usage: __client SOCKET TMUX")
		return 2
	}
	socket, tmux := args[0], args[1]
	// Like the tmux client, which reads them as keys in raw mode.
	signal.Ignore(syscall.SIGINT, syscall.SIGQUIT)
	winch := make(chan os.Signal, 1)
	signal.Notify(winch, syscall.SIGWINCH)
	for rows, cols := terminalSize(0); rows == 0 && cols == 0; rows, cols = terminalSize(0) {
		select {
		case <-winch:
		case <-time.After(5 * time.Second):
		}
		if !hasSession(tmux) {
			return 0
		}
	}
	signal.Stop(winch)
	// dtach marks the socket executable while attached. Detach when the relay
	// leaves so tmux sets up a new terminal on the next attachment.
	terminal, err := os.Readlink("/proc/self/fd/0")
	if err != nil {
		fmt.Fprintln(os.Stderr, "bubble: "+err.Error())
		return 1
	}
	go func() {
		for {
			time.Sleep(time.Second)
			if info, err := os.Stat(socket); err != nil || info.Mode()&0o100 == 0 {
				_ = exec.Command(tmux, "-S", tmuxSocket, "detach-client", "-t", terminal).Run()
				return
			}
		}
	}()
	cmd := exec.Command(tmux, "-S", tmuxSocket, "attach-session", "-t", tmuxSession)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if term := os.Getenv("TERM"); term == "" || term == "dumb" {
		// The launch had no terminal that tmux could use; this one is likelier.
		cmd.Env = append(os.Environ(), "TERM=xterm-256color")
	}
	return exitStatus(cmd.Run())
}

func execCommand(command []string) int {
	if len(command) == 0 {
		fmt.Fprintln(os.Stderr, "bubble: usage: __exec COMMAND...")
		return 2
	}
	path, err := exec.LookPath(command[0])
	if errors.Is(err, exec.ErrDot) {
		err = nil // as for a direct launch, whose execvp searches relative entries
	}
	if err == nil {
		err = syscall.Exec(path, command, os.Environ())
	}
	fmt.Fprintln(os.Stderr, "bubble: "+err.Error())
	return 127
}

func hasSession(tmux string) bool {
	return exec.Command(tmux, "-S", tmuxSocket, "has-session", "-t", tmuxSession).Run() == nil
}

// tmuxArguments keeps trailing semicolons literal, where tmux would end its
// command.
func tmuxArguments(command []string) []string {
	escaped := make([]string, len(command))
	for i, arg := range command {
		if strings.HasSuffix(arg, ";") {
			arg = strings.TrimSuffix(arg, ";") + `\;`
		}
		escaped[i] = arg
	}
	return escaped
}

// terminalSize returns the size of the terminal fd, or zeros, as for a pty
// until a dtach client attaches.
func terminalSize(fd int) (rows, cols uint16) {
	var size struct{ rows, cols, x, y uint16 }
	syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.TIOCGWINSZ, uintptr(unsafe.Pointer(&size)))
	return size.rows, size.cols
}

func isTerminal(fd int) bool {
	var termios syscall.Termios
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.TCGETS, uintptr(unsafe.Pointer(&termios)))
	return errno == 0
}
