package main

import (
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
)

const socketTimeout = 10 * time.Second

var sessionIDPattern = regexp.MustCompile(`^[0-9a-f]{12}$`)

func runtimeRoot() string {
	if dir := os.Getenv("XDG_RUNTIME_DIR"); filepath.IsAbs(dir) {
		return dir
	}
	return sandboxRuntimeDir()
}

func sandboxRuntimeDir() string {
	return fmt.Sprintf("/run/user/%d", os.Getuid())
}

// Only the per-session run/ directories are mounted in sandboxes.
func runtimeBase(id string) string {
	return filepath.Join(runtimeRoot(), "bubble", id)
}

func prepareRuntime(base string) error {
	if err := privateDir(runtimeRoot(), false); err != nil {
		return err
	}
	for _, dir := range []string{filepath.Dir(base), base} {
		if err := privateDir(dir, true); err != nil {
			return err
		}
	}
	return nil
}

func privateDir(path string, create bool) error {
	info, err := os.Lstat(path)
	if create && errors.Is(err, fs.ErrNotExist) {
		if err = os.Mkdir(path, 0o700); err == nil || errors.Is(err, fs.ErrExist) {
			info, err = os.Lstat(path)
		}
	}
	if err != nil {
		return fmt.Errorf("runtime directory: %w", err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || info.Mode().Perm()&0o077 != 0 || !ok || int(st.Uid) != os.Getuid() {
		return fmt.Errorf("runtime directory %s must be a directory owned by you with mode 0700", path)
	}
	return nil
}

// sessionInfo describes a running sandbox, in ID/info.json. Its supervisor
// holds ID/lock while it runs.
type sessionInfo struct {
	ID         string    `json:"id"`
	PID        int       `json:"pid"`
	PIDStart   string    `json:"pidStart"`
	Started    time.Time `json:"started"`
	Project    string    `json:"project"`
	Command    []string  `json:"command"`
	Network    string    `json:"network"`
	Docker     bool      `json:"docker,omitempty"`
	Attachable bool      `json:"attachable"`
}

func newSessionID() string {
	id := make([]byte, 6)
	rand.Read(id) // never fails
	return hex.EncodeToString(id)
}

func sessionFile(base, id, name string) string {
	return filepath.Join(base, id, name)
}

// createLock creates a new sandbox's directory, and locks its lock, which its
// supervisor inherits.
func createLock(base, id string) (*os.File, error) {
	if err := os.Mkdir(filepath.Join(base, id), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(sessionFile(base, id, "lock"), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err == nil {
		if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			f.Close()
		}
	}
	if err != nil {
		removeSession(base, id)
		return nil, err
	}
	return f, nil
}

// held reports whether a supervisor holds a lock.
func held(lock string) bool {
	f, err := os.Open(lock)
	if err != nil {
		return false
	}
	defer f.Close()
	return errors.Is(syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB), syscall.EWOULDBLOCK)
}

// removeSession removes a sandbox's directory, its lock last, so that nothing
// lacks a lock while the rest remains.
func removeSession(base, id string) {
	for _, name := range []string{"run", "log", "info.json", "lock", ""} {
		os.RemoveAll(sessionFile(base, id, name))
	}
}

func writeSessionInfo(base string, info sessionInfo) error {
	data, err := json.Marshal(info)
	if err != nil {
		return err
	}
	return os.WriteFile(sessionFile(base, info.ID, "info.json"), data, 0o600) // bubble ls skips it until complete
}

// orphanAge is how long a launch may take between locking and describing its
// sandbox.
const orphanAge = time.Minute

// listSessions returns the running sandboxes, and removes the directories of
// those that ended without removing them.
func listSessions(base string) ([]sessionInfo, error) {
	entries, err := os.ReadDir(base)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err == nil {
		err = privateDir(base, false)
	}
	if err != nil {
		return nil, err
	}
	var live []sessionInfo
	for _, entry := range entries {
		id := entry.Name()
		if !sessionIDPattern.MatchString(id) {
			continue
		}
		data, err := os.ReadFile(sessionFile(base, id, "info.json"))
		if !held(sessionFile(base, id, "lock")) {
			// Allow time for a new launch to acquire its lock.
			if dir, statErr := entry.Info(); err == nil || statErr == nil && time.Since(dir.ModTime()) > orphanAge {
				removeSession(base, id)
			}
			continue
		}
		var info sessionInfo
		if err == nil {
			err = json.Unmarshal(data, &info)
		}
		if err == nil && info.ID == id {
			live = append(live, info)
		}
	}
	slices.SortFunc(live, func(a, b sessionInfo) int { return a.Started.Compare(b.Started) })
	return live, nil
}

func printSessions(cfg *Config) error {
	sessions, err := listSessions(runtimeBase(cfg.ID))
	if err != nil {
		return err
	}
	for _, s := range sessions {
		kind := "session"
		if !s.Attachable {
			kind = "direct"
		}
		access := s.Network
		if s.Docker {
			access += ",unconfined:docker"
		}
		fmt.Printf("%s\t%s\t%s\t%s\t%s\t%s\n", s.ID, s.Started.Local().Format("2006-01-02 15:04"), kind, access,
			oneLine(cmp.Or(s.Project, "-")), oneLine(shellJoin(s.Command)))
	}
	return nil
}

// oneLine escapes control characters, such as tabs and newlines, which would
// break bubble ls's lines of tab-separated fields.
func oneLine(text string) string {
	var b strings.Builder
	for _, r := range text {
		if unicode.IsControl(r) {
			b.WriteString(strings.Trim(strconv.QuoteRune(r), "'"))
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// An empty ID selects the sole attachable session.
func findSession(base, id string) (sessionInfo, error) {
	if id != "" && !sessionIDPattern.MatchString(id) {
		return sessionInfo{}, fmt.Errorf("%q is not a session ID; see bubble ls", id)
	}
	sessions, err := listSessions(base)
	if err != nil {
		return sessionInfo{}, err
	}
	if id == "" {
		var ids []string
		for _, s := range sessions {
			if s.Attachable {
				ids = append(ids, s.ID)
			}
		}
		switch len(ids) {
		case 0:
			return sessionInfo{}, errors.New("no session is running")
		case 1:
			id = ids[0]
		default:
			return sessionInfo{}, fmt.Errorf("sessions %s are running; name one", strings.Join(ids, ", "))
		}
	}
	for _, s := range sessions {
		if s.ID == id {
			return s, nil
		}
	}
	return sessionInfo{}, fmt.Errorf("session %s is not running", id)
}

func attachSession(cfg *Config, id string) (int, error) {
	base := runtimeBase(cfg.ID)
	s, err := findSession(base, id)
	if err != nil {
		return 1, err
	}
	if !s.Attachable {
		return 1, fmt.Errorf("%s runs in a terminal, not a session; it can only be stopped", s.ID)
	}
	if !isTerminal(0) || !isTerminal(1) {
		return 1, fmt.Errorf("attaching to session %s needs a terminal", s.ID)
	}
	dtach, err := lookTool("dtach")
	if err != nil {
		return 1, err
	}
	lock := sessionFile(base, s.ID, "lock")
	socket, err := openSocket(base, s.ID, func() bool { return held(lock) })
	if err != nil {
		return 1, fmt.Errorf("session %s: %w", s.ID, err)
	}
	detached := false
	if socket != nil {
		defer socket.Close()
		if detached, err = attach(dtach, base, s.ID, socket); err != nil {
			return 1, err
		}
	}
	reportDetach(s.ID, detached)
	return 0, nil
}

func reportDetach(id string, detached bool) {
	if detached {
		fmt.Fprintf(os.Stderr, "Session %s is still running; reattach with: bubble attach %s\n", id, id)
	} else {
		fmt.Fprintf(os.Stderr, "Session %s ended.\n", id)
	}
}

var errNoSocket = errors.New("timed out waiting for its socket")

// Open the session's socket without following sandbox-controlled symlinks.
// A session that ends before offering an attachment returns a nil socket.
func openSocket(base, id string, alive func() bool) (*os.File, error) {
	socket := filepath.Join(sessionFile(base, id, "run"), socketName)
	for deadline := time.Now().Add(socketTimeout); alive(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			return nil, errNoSocket
		}
		f, err := openPath(socket, syscall.O_NOFOLLOW)
		if errors.Is(err, syscall.ENOENT) {
			continue
		} else if err != nil {
			return nil, &fs.PathError{Op: "open", Path: socket, Err: err}
		}
		var st syscall.Stat_t
		if err := syscall.Fstat(int(f.Fd()), &st); err != nil || st.Mode&syscall.S_IFMT != syscall.S_IFSOCK || int(st.Uid) != os.Getuid() {
			f.Close()
			return nil, fmt.Errorf("%s is not a socket of yours", socket)
		}
		return f, nil
	}
	return nil, nil
}

func attach(dtach, base, id string, socket *os.File) (detached bool, err error) {
	lock := sessionFile(base, id, "lock")
	var st syscall.Stat_t
	if err := syscall.Fstat(int(socket.Fd()), &st); err != nil {
		return false, err
	}
	// dtach leaves Ctrl-\ to tmux (-E), which restores the terminal as it
	// detaches, and Ctrl-Z to the agent (-z).
	cmd := exec.Command(dtach, "-a", "/proc/self/fd/3", "-E", "-r", "winch", "-z")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.ExtraFiles = []*os.File{socket}
	relayErr := cmd.Run()
	// A session offers a new socket after a detach, and exits as it ends.
	for deadline := time.Now().Add(socketTimeout); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if !held(lock) {
			return false, nil
		}
		var now syscall.Stat_t
		if syscall.Lstat(socket.Name(), &now) == nil && now.Ino != st.Ino && relayErr == nil {
			return true, nil
		}
	}
	if relayErr != nil {
		return false, fmt.Errorf("dtach failed to relay session %s, which may still run (see bubble ls): %w", id, relayErr)
	}
	return false, fmt.Errorf("session %s neither ended nor offered another attachment; see bubble ls", id)
}

func stopSession(cfg *Config, id string) error {
	if id == "" {
		return errors.New("usage: bubble stop ID; see bubble ls")
	}
	base := runtimeBase(cfg.ID)
	s, err := findSession(base, id)
	if err != nil {
		return err
	}
	// FindProcess opens a pidfd, which keeps naming the process that passes
	// the check below, even if its PID gets reused after it exits.
	proc, err := os.FindProcess(s.PID)
	if err != nil {
		return fmt.Errorf("session %s: %w", id, err)
	}
	defer proc.Release()
	if processStart(s.PID) != s.PIDStart {
		return fmt.Errorf("session %s: process %d is not its supervisor", id, s.PID)
	}
	lock := sessionFile(base, id, "lock")
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		if err := proc.Signal(sig); err != nil && !errors.Is(err, os.ErrProcessDone) {
			return fmt.Errorf("session %s: %w", id, err)
		}
		for deadline := time.Now().Add(5 * time.Second); held(lock) && time.Now().Before(deadline); {
			time.Sleep(20 * time.Millisecond)
		}
		if !held(lock) {
			// Its supervisor removes the files, unless a signal ended it first.
			removeSession(base, id)
			fmt.Fprintf(os.Stderr, "Stopped %s.\n", id)
			return nil
		}
	}
	return fmt.Errorf("session %s still runs after SIGKILL", id)
}

// processStart returns the start time of a live process, or "".
func processStart(pid int) string {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return ""
	}
	// The fields after the command name start with the state, the third
	// field; the start time is the 22nd.
	i := strings.LastIndexByte(string(data), ')')
	if i < 0 {
		return ""
	}
	fields := strings.Fields(string(data[i+1:]))
	if len(fields) < 20 || fields[0] == "Z" || fields[0] == "X" {
		return ""
	}
	return fields[19]
}
