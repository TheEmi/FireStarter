//go:build linux

// Command firestarter-agent runs inside FireStarter microVMs (started by
// /firestarter-init) and gives the host shell access over virtio-vsock: it
// listens on vsock port 52 and, per connection, runs a shell or command on a
// pseudo-terminal (or pipes), relaying input and output with the framing of
// package agentproto. It inherits the app's environment and working
// directory, and runs as root.
package main

import (
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"

	"firestarter/internal/agentproto"
)

func main() {
	log.SetFlags(0)
	log.SetPrefix("firestarter-agent: ")
	if p := os.Getenv("FIRESTARTER_AGENT_UNIX"); p != "" {
		serveUnix(p) // testing without a VM
		return
	}
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		log.Fatalf("vsock: %v (the kernel needs CONFIG_VIRTIO_VSOCKETS)", err)
	}
	if err := unix.Bind(fd, &unix.SockaddrVM{CID: unix.VMADDR_CID_ANY, Port: agentproto.Port}); err != nil {
		log.Fatalf("bind vsock port %d: %v", agentproto.Port, err)
	}
	if err := unix.Listen(fd, 16); err != nil {
		log.Fatalf("listen: %v", err)
	}
	for {
		nfd, peer, err := unix.Accept4(fd, unix.SOCK_CLOEXEC)
		if err != nil {
			if errors.Is(err, unix.EINTR) || errors.Is(err, unix.ECONNABORTED) {
				continue
			}
			log.Fatalf("accept: %v", err)
		}
		// Only the host (FireStarter through Firecracker) may open a root
		// shell; with vsock loopback a process in the guest could connect too.
		if vm, ok := peer.(*unix.SockaddrVM); !ok || vm.CID != unix.VMADDR_CID_HOST {
			unix.Close(nfd)
			continue
		}
		go session(os.NewFile(uintptr(nfd), "vsock"))
	}
}

type conn struct {
	f  io.ReadWriter
	mu sync.Mutex
}

func (c *conn) send(t byte, p []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return agentproto.WriteFrame(c.f, t, p)
}

func (c *conn) sendJSON(t byte, v any) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return agentproto.WriteJSON(c.f, t, v)
}

func session(f io.ReadWriteCloser) {
	defer f.Close()
	c := &conn{f: f}
	t, p, err := agentproto.ReadFrame(f)
	if err != nil || t != agentproto.TStart {
		return
	}
	var st agentproto.Start
	if err := jsonUnmarshal(p, &st); err != nil {
		c.sendJSON(agentproto.TExit, agentproto.Exit{Code: -1, Error: "bad start frame"})
		return
	}
	code, err := run(c, st)
	ex := agentproto.Exit{Code: code}
	if err != nil {
		ex.Error = err.Error()
	}
	c.sendJSON(agentproto.TExit, ex)
}

func shell() []string {
	for _, sh := range []string{"/bin/bash", "/bin/ash", "/bin/sh"} {
		if _, err := os.Stat(sh); err == nil {
			return []string{sh}
		}
	}
	return []string{"/bin/sh"}
}

func run(c *conn, st agentproto.Start) (int, error) {
	argv := st.Cmd
	if len(argv) == 0 {
		argv = shell()
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = append(os.Environ(), st.Env...)
	if os.Getenv("TERM") == "" {
		cmd.Env = append(cmd.Env, "TERM=xterm-256color")
	}
	if os.Getenv("HOME") == "" {
		cmd.Env = append(cmd.Env, "HOME=/root")
	}

	var input io.WriteCloser
	var outputs []io.Reader
	var ptmx *os.File
	if st.TTY {
		m, s, err := openPTY()
		if err != nil {
			return -1, err
		}
		ptmx = m
		defer m.Close()
		setSize(m, st.Size)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = s, s, s
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
		if err := cmd.Start(); err != nil {
			s.Close()
			return -1, err
		}
		s.Close()
		input, outputs = m, []io.Reader{m}
	} else {
		in, err := cmd.StdinPipe()
		if err != nil {
			return -1, err
		}
		out, _ := cmd.StdoutPipe()
		errp, _ := cmd.StderrPipe()
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			return -1, err
		}
		input, outputs = in, []io.Reader{out, errp}
	}

	// Host -> guest: stdin, resizes, EOF. A closed connection hangs up the session.
	go func() {
		for {
			t, p, err := agentproto.ReadFrame(c.f)
			if err != nil {
				if cmd.Process != nil {
					cmd.Process.Signal(syscall.SIGHUP)
				}
				input.Close()
				return
			}
			switch t {
			case agentproto.TData:
				input.Write(p)
			case agentproto.TResize:
				var sz agentproto.Size
				if jsonUnmarshal(p, &sz) == nil && ptmx != nil {
					setSize(ptmx, sz)
				}
			case agentproto.TEOF:
				if ptmx == nil {
					input.Close()
				}
			}
		}
	}()

	var wg sync.WaitGroup
	for _, r := range outputs {
		wg.Add(1)
		go func(r io.Reader) {
			defer wg.Done()
			buf := make([]byte, 32<<10)
			for {
				n, err := r.Read(buf)
				if n > 0 {
					if c.send(agentproto.TData, buf[:n]) != nil {
						return
					}
				}
				if err != nil {
					return // EIO on the pty master once the shell has exited
				}
			}
		}(r)
	}
	err := cmd.Wait()
	if ptmx != nil {
		// Output still buffered in the pty is read until EIO; processes the
		// shell left in the background may keep the pty open, so don't wait.
		done := make(chan struct{})
		go func() { wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-timeAfter():
		}
	} else {
		wg.Wait()
	}
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return ee.ExitCode(), nil
		}
		return -1, err
	}
	return 0, nil
}

func openPTY() (*os.File, *os.File, error) {
	m, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("open /dev/ptmx: %w (is devpts mounted on /dev/pts?)", err)
	}
	fd := int(m.Fd())
	if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		m.Close()
		return nil, nil, fmt.Errorf("unlock pty: %w", err)
	}
	n, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	if err != nil {
		m.Close()
		return nil, nil, fmt.Errorf("pty number: %w", err)
	}
	s, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		m.Close()
		return nil, nil, err
	}
	return m, s, nil
}

func setSize(f *os.File, sz agentproto.Size) {
	if sz.Rows == 0 || sz.Cols == 0 {
		return
	}
	unix.IoctlSetWinsize(int(f.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Row: sz.Rows, Col: sz.Cols})
}
