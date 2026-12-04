package main

import (
	"bytes"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

func init() {
	// The supervisor drops its capabilities and starts bwrap on the main
	// thread, as capabilities and the parent-death signal are per thread.
	runtime.LockOSThread()
}

// The launcher passes instructions in a file to keep them out of the process
// arguments. Gob preserves arguments containing arbitrary bytes.
type supervision struct {
	Bwrap         string
	Args          []string
	Files         int // how many files bwrap inherits
	Nft, Ruleset  string
	Base, Session string
}

func (p *plan) run() (int, error) {
	cmd, log, err := p.startSupervisor()
	if err != nil {
		return 1, err
	}
	if log != nil {
		defer log.Close()
		return p.attachStarted(cmd, log)
	}

	// Forward signals that were sent to the launcher alone.
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer func() {
		signal.Stop(signals)
		close(signals)
	}()
	go func() {
		for sig := range signals {
			_ = cmd.Process.Signal(sig)
		}
	}()
	return exitStatus(cmd.Wait()), nil
}

// The supervisor takes ownership of the session directory once it can start bwrap.
func (p *plan) startSupervisor() (_ *exec.Cmd, _ *os.File, err error) {
	var log *os.File
	defer func() {
		if err != nil {
			if log != nil {
				log.Close()
			}
			p.discard()
		} else {
			p.close()
		}
	}()
	if err := p.prepare(); err != nil {
		return nil, nil, err
	}
	bwrap, err := lookTool("bwrap")
	if err != nil {
		return nil, nil, err
	}
	// Pass the sandbox's environment as arguments so variables such as
	// LD_PRELOAD cannot affect bwrap itself.
	var setenv []byte
	for _, name := range slices.Sorted(maps.Keys(p.env)) {
		setenv = fmt.Appendf(setenv, "--setenv\x00%s\x00%s\x00", name, p.env[name])
	}
	envFile, err := dataFile("environment", setenv)
	if err != nil {
		return nil, nil, err
	}
	defer envFile.Close()
	// bwrap inherits these files at 3 and up.
	var files []*os.File
	pass := func(f *os.File) string {
		files = append(files, f)
		return strconv.Itoa(2 + len(files))
	}
	args := p.bwrapArgs(pass(envFile), pass)
	s := supervision{Bwrap: bwrap, Args: args, Files: len(files), Base: p.base, Session: p.sid}
	var pasta string
	if p.net.mode == "internet" {
		if uidMap, _ := os.ReadFile("/proc/self/uid_map"); pastaRunsAsNobody(os.Geteuid(), uidMap) {
			return nil, nil, errors.New("--net internet doesn't work as root, as pasta switches to nobody; use --net host")
		}
		if pasta, err = lookTool("pasta"); err != nil {
			return nil, nil, err
		}
		if s.Nft, err = lookTool("nft"); err != nil {
			return nil, nil, err
		}
		s.Ruleset = p.net.nftRuleset()
	}
	var data bytes.Buffer
	if err := gob.NewEncoder(&data).Encode(s); err != nil {
		return nil, nil, err
	}
	instructions, err := dataFile("supervision", data.Bytes())
	if err != nil {
		return nil, nil, err
	}
	defer instructions.Close()
	readyR, readyW, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	defer readyR.Close()
	defer readyW.Close()

	cmd := exec.Command("/proc/self/exe", "__supervise")
	cmd.Args[0] = "bubble"
	cmd.ExtraFiles = slices.Concat([]*os.File{instructions, readyR, p.lock}, files)
	cmd.SysProcAttr = &syscall.SysProcAttr{}
	if p.net.mode == "internet" {
		newNamespaces(cmd.SysProcAttr)
	}
	if p.session {
		// The session outlives the launcher, in its own process session.
		log, err = os.OpenFile(sessionFile(p.base, p.sid, "log"), os.O_RDWR|os.O_CREATE|os.O_EXCL|os.O_APPEND, 0o600)
		if err != nil {
			return nil, nil, err
		}
		cmd.Stdout, cmd.Stderr = log, log
		cmd.SysProcAttr.Setsid = true
	} else {
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		cmd.SysProcAttr.Pdeathsig = syscall.SIGKILL
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	readyR.Close()

	info := sessionInfo{
		ID: p.sid, PID: cmd.Process.Pid, PIDStart: processStart(cmd.Process.Pid), Started: time.Now(),
		Project: p.project, Command: p.opts.command, Network: p.net.mode, Docker: p.opts.docker,
		Attachable: p.session,
	}
	if p.net.mode == "internet" {
		err = attachPasta(pasta, p.net.pastaArgs(), cmd.Process.Pid)
	}
	if err == nil {
		err = writeSessionInfo(p.base, info)
	}
	if err == nil {
		_, err = readyW.Write([]byte{1})
	}
	readyW.Close()
	if err != nil {
		_ = cmd.Wait() // the supervisor exits without starting bwrap
		return nil, nil, err
	}
	return cmd, log, nil
}

func (p *plan) attachStarted(cmd *exec.Cmd, log *os.File) (int, error) {
	done := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = cmd.Wait()
		close(done)
	}()
	running := func() bool {
		select {
		case <-done:
			return false
		default:
			return true
		}
	}
	socket, err := openSocket(p.base, p.sid, running)
	switch {
	case errors.Is(err, errNoSocket):
		_ = cmd.Process.Signal(syscall.SIGTERM)
		<-done
		return 1, fmt.Errorf("timed out starting the session:\n%s", readLog(log))
	case err != nil:
		return 1, fmt.Errorf("session %s: %w", p.sid, err)
	case socket == nil:
		if status := exitStatus(waitErr); status != 0 {
			return status, fmt.Errorf("the session failed:\n%s", readLog(log))
		}
		reportDetach(p.sid, false) // it ended before offering an attachment
		return 0, nil
	}
	defer socket.Close()
	if !isTerminal(0) || !isTerminal(1) {
		fmt.Fprintf(os.Stderr, "Started session %s; attach from a terminal with: bubble attach %s\n", p.sid, p.sid)
		return 0, nil
	}
	detached, err := attach(p.dtach, p.base, p.sid, socket)
	if err != nil {
		return 1, err
	}
	reportDetach(p.sid, detached)
	if detached {
		return 0, nil
	}
	<-done
	status := exitStatus(waitErr)
	if status != 0 {
		if text := readLog(log); text != "" {
			fmt.Fprintln(os.Stderr, text)
		}
	}
	return status, nil
}

func readLog(log *os.File) string {
	// The supervisor shares the file offset.
	data, _ := io.ReadAll(io.NewSectionReader(log, 0, 1<<20))
	return strings.TrimSpace(string(data))
}

// supervise runs as `bubble __supervise`, with the launcher's instructions at
// descriptor 3, the ready pipe at 4, the sandbox's lock at 5 and bwrap's files
// from 6. It starts bwrap only on a byte from the ready pipe: EOF means that the
// launcher failed, which bwrap's own --block-fd would take for ready.
func supervise() int {
	fail := func(err error) int {
		fmt.Fprintln(os.Stderr, "bubble: "+err.Error())
		return 1
	}
	// Of these descriptors, bwrap inherits only its own, at 3 and up.
	if err := closeOnExec(); err != nil {
		return fail(err)
	}
	instructions := os.NewFile(3, "instructions")
	var s supervision
	err := gob.NewDecoder(instructions).Decode(&s)
	instructions.Close()
	if err != nil {
		return fail(err)
	}
	defer removeSession(s.Base, s.Session)
	ready := os.NewFile(4, "ready")
	n, _ := ready.Read(make([]byte, 1))
	ready.Close()
	if n != 1 {
		return 1 // the launcher reports why
	}
	if s.Ruleset != "" {
		nft := exec.Command(s.Nft, "-f", "-")
		nft.Stdin = strings.NewReader(s.Ruleset)
		nft.Stdout, nft.Stderr = os.Stderr, os.Stderr
		if err := nft.Run(); err != nil {
			return fail(fmt.Errorf("nft: %v", err))
		}
		if err := dropCapabilities(); err != nil {
			return fail(fmt.Errorf("drop capabilities: %w", err))
		}
	}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	cmd := exec.Command(s.Bwrap, s.Args...)
	cmd.Env = []string{}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	for i := range s.Files {
		cmd.ExtraFiles = append(cmd.ExtraFiles, os.NewFile(uintptr(6+i), "bwrap"))
	}
	if err := cmd.Start(); err != nil {
		return fail(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return exitStatus(err)
	case sig := <-signals:
		_ = cmd.Process.Kill()
		<-done
		return 128 + int(sig.(syscall.Signal))
	}
}

func closeOnExec() error {
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if fd, err := strconv.Atoi(entry.Name()); err == nil && fd > 2 {
			syscall.CloseOnExec(fd)
		}
	}
	return nil
}

// dropCapabilities clears every capability set of every thread, which clears
// the ambient ones too, so that bwrap and the sandbox start without
// CAP_NET_ADMIN.
func dropCapabilities() error {
	header := struct {
		version uint32
		pid     int32
	}{version: 0x20080522} // _LINUX_CAPABILITY_VERSION_3
	var data [2]struct{ effective, permitted, inheritable uint32 }
	_, _, errno := syscall.AllThreadsSyscall(syscall.SYS_CAPSET, uintptr(unsafe.Pointer(&header)), uintptr(unsafe.Pointer(&data)), 0)
	if errno == syscall.ENOTSUP { // with cgo: bwrap starts from this thread, which init locks
		_, _, errno = syscall.RawSyscall(syscall.SYS_CAPSET, uintptr(unsafe.Pointer(&header)), uintptr(unsafe.Pointer(&data)), 0)
	}
	if errno != 0 {
		return errno
	}
	status, err := os.ReadFile("/proc/thread-self/status")
	if err != nil {
		return err
	}
	for _, field := range []string{"CapInh", "CapPrm", "CapEff", "CapAmb"} {
		if !strings.Contains(string(status), "\n"+field+":\t0000000000000000\n") {
			return fmt.Errorf("%s remains", field)
		}
	}
	return nil
}

// exitStatus returns a finished command's status, as a shell reports it.
func exitStatus(err error) int {
	var exitErr *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &exitErr):
		if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return 128 + int(status.Signal())
		}
		return exitErr.ExitCode()
	}
	fmt.Fprintln(os.Stderr, "bubble: "+err.Error())
	return 1
}
