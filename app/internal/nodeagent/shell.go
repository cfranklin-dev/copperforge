package nodeagent

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"strconv"
	"sync"
	"syscall"
	"time"

	"copperforge/internal/nodeproto"

	"github.com/creack/pty"
)

// Shells (issue #126 phase 3): a PTY running a login shell as the
// unprivileged coppersmith user, never root. Copperforge sends only
// keystrokes and sizes; the command is fixed here. Shells belong to the
// connection: when it drops, they are killed.

// shellInputQueue is how many keystroke chunks may wait for the PTY.
const shellInputQueue = 64

// shellSession is one running shell. Keystrokes go through in, written by
// the shell's own goroutine, so a stuck PTY never blocks the connection.
type shellSession struct {
	pty  *os.File
	cmd  *exec.Cmd
	in   chan []byte
	done chan struct{}
	once sync.Once
}

func (sh *shellSession) kill() {
	sh.once.Do(func() {
		close(sh.done)
		if sh.cmd.Process != nil {
			// The shell leads its own session (Setsid): kill the group.
			_ = syscall.Kill(-sh.cmd.Process.Pid, syscall.SIGKILL)
		}
		_ = sh.pty.Close()
	})
}

// shells are the running shells of the current connection.
type shells struct {
	mu   sync.Mutex
	byID map[string]*shellSession
}

// appUser describes the coppersmith user for commands that run as it.
type appUser struct {
	cred *syscall.Credential
	home string
	run  string // XDG_RUNTIME_DIR
}

// lookupAppUser returns coppersmith's credentials, supplementary groups
// included (adm and systemd-journal, which let it read logs).
func lookupAppUser() (appUser, error) {
	u, err := user.Lookup(AppUser)
	if err != nil {
		return appUser{}, errors.New("the coppersmith user does not exist yet: set the node up first (Settings)")
	}
	uid, err1 := strconv.Atoi(u.Uid)
	gid, err2 := strconv.Atoi(u.Gid)
	if err1 != nil || err2 != nil {
		return appUser{}, fmt.Errorf("unexpected IDs for %s", AppUser)
	}
	cred := &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid)}
	if ids, err := u.GroupIds(); err == nil {
		for _, g := range ids {
			if n, err := strconv.Atoi(g); err == nil && n != 0 {
				cred.Groups = append(cred.Groups, uint32(n))
			}
		}
	}
	return appUser{cred: cred, home: u.HomeDir, run: "/run/user/" + u.Uid}, nil
}

// env is a login-like environment for coppersmith.
func (u appUser) env() []string {
	return []string{
		"HOME=" + u.home, "USER=" + AppUser, "LOGNAME=" + AppUser, "SHELL=/bin/bash",
		"PATH=/usr/local/bin:/usr/bin:/bin", "TERM=xterm-256color", "LANG=C.UTF-8",
		"XDG_RUNTIME_DIR=" + u.run, "DOCKER_HOST=unix://" + u.run + "/docker.sock",
	}
}

// asUser makes cmd run as coppersmith.
func (u appUser) asUser(cmd *exec.Cmd) *exec.Cmd {
	cmd.Dir, cmd.Env = u.home, u.env()
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: u.cred}
	return cmd
}

// appShellCommand is the coppersmith user's login shell, with the
// environment a login would give it (and DOCKER_HOST for rootless Docker).
func appShellCommand() (*exec.Cmd, error) {
	u, err := lookupAppUser()
	if err != nil {
		return nil, err
	}
	return u.asUser(exec.Command("/bin/bash", "--login")), nil
}

// openShell starts a shell and pumps its output to send until it exits.
func (a *Agent) openShell(sh *shells, o nodeproto.ShellOpen, send func(string, any) error) {
	exit := func(reason string) {
		_ = send(nodeproto.TypeShellExit, nodeproto.ShellExit{ID: o.ID, Reason: reason})
	}
	if !nodeproto.ValidShellID(o.ID) {
		return
	}
	sh.mu.Lock()
	if sh.byID == nil {
		sh.byID = map[string]*shellSession{}
	}
	if _, dup := sh.byID[o.ID]; dup || len(sh.byID) >= nodeproto.MaxShells {
		sh.mu.Unlock()
		exit(fmt.Sprintf("refused: at most %d shells per node", nodeproto.MaxShells))
		return
	}
	newCmd := a.ShellCommand
	if newCmd == nil {
		newCmd = appShellCommand
	}
	cmd, err := newCmd()
	if err != nil {
		sh.mu.Unlock()
		exit(err.Error())
		return
	}
	cols, rows := nodeproto.ClampSize(o.Cols, o.Rows)
	f, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: uint16(cols), Rows: uint16(rows)})
	if err != nil {
		sh.mu.Unlock()
		exit("could not start the shell: " + err.Error())
		return
	}
	s := &shellSession{pty: f, cmd: cmd, in: make(chan []byte, shellInputQueue), done: make(chan struct{})}
	sh.byID[o.ID] = s
	sh.mu.Unlock()
	go func() {
		for {
			select {
			case <-s.done:
				return
			case b := <-s.in:
				if _, err := f.Write(b); err != nil {
					s.kill()
					return
				}
			}
		}
	}()
	a.Log.Info("shell opened", "shell", o.ID)
	go func() {
		buf := make([]byte, 16<<10)
		for {
			n, err := f.Read(buf)
			if n > 0 {
				if send(nodeproto.TypeShellOutput, nodeproto.ShellData{ID: o.ID, Data: append([]byte(nil), buf[:n]...)}) != nil {
					break
				}
			}
			if err != nil {
				break
			}
		}
		s.kill()
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		reason := "the shell exited"
		select {
		case err := <-done:
			if err != nil {
				reason = "the shell exited: " + err.Error()
			}
		case <-time.After(5 * time.Second):
		}
		sh.mu.Lock()
		delete(sh.byID, o.ID)
		sh.mu.Unlock()
		exit(reason)
		a.Log.Info("shell closed", "shell", o.ID)
	}()
}

func (sh *shells) get(id string) *shellSession {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	return sh.byID[id]
}

// input queues keystrokes for a shell. A shell whose input backs up (the
// program does not read) is killed rather than blocking the connection.
func (sh *shells) input(d nodeproto.ShellData) {
	s := sh.get(d.ID)
	if s == nil || len(d.Data) > nodeproto.MaxShellChunk {
		return
	}
	select {
	case s.in <- d.Data:
	case <-s.done:
	default:
		s.kill()
	}
}

// resize changes a shell's terminal size.
func (sh *shells) resize(r nodeproto.ShellResize) {
	if s := sh.get(r.ID); s != nil {
		cols, rows := nodeproto.ClampSize(r.Cols, r.Rows)
		_ = pty.Setsize(s.pty, &pty.Winsize{Cols: uint16(cols), Rows: uint16(rows)})
	}
}

// close kills a shell (its output pump then reports the exit).
func (sh *shells) close(id string) {
	if s := sh.get(id); s != nil {
		s.kill()
	}
}

// closeAll kills every shell (the connection ended).
func (sh *shells) closeAll() {
	sh.mu.Lock()
	list := make([]*shellSession, 0, len(sh.byID))
	for _, s := range sh.byID {
		list = append(list, s)
	}
	sh.mu.Unlock()
	for _, s := range list {
		s.kill()
	}
}
