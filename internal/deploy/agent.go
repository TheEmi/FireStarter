package deploy

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"firestarter/internal/agentproto"
	"firestarter/internal/store"
	"firestarter/internal/vmm"
)

// AgentBin finds the guest agent binary for the build architecture: next to
// the firestarter binary, or in <data>/bin. It returns "" when there is none
// (deployments then have no shell) or when the guest architecture differs
// from the host's, since the agent is built for the host.
func (m *Manager) AgentBin(arch string) string {
	if want := map[string]string{"x86_64": "amd64", "amd64": "amd64", "arm64": "arm64", "aarch64": "arm64"}[arch]; want != "" && want != runtime.GOARCH {
		return ""
	}
	cands := []string{filepath.Join(m.DataDir, "bin", "firestarter-agent")}
	if exe, err := os.Executable(); err == nil {
		cands = append([]string{filepath.Join(filepath.Dir(exe), "firestarter-agent")}, cands...)
	}
	for _, c := range cands {
		if fi, err := os.Stat(c); err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0 {
			return c
		}
	}
	return ""
}

// ErrNoAgent explains why an app has no shell.
var ErrNoAgent = errors.New("no shell for this deployment: it was built without the guest agent (deploy again with firestarter-agent installed next to firestarter)")

// DialAgent connects to the guest agent of the app's running VM over vsock.
func (m *Manager) DialAgent(appID string) (net.Conn, error) {
	app, err := m.Store.App(appID)
	if err != nil {
		return nil, err
	}
	if app.Kind != store.KindMicroVM {
		return nil, errors.New("unikernels have no shell")
	}
	if m.VMM.PID(appID) == 0 {
		return nil, errors.New("the VM is not running")
	}
	d, err := m.Store.Deployment(app.ActiveDeployment)
	if err != nil {
		return nil, err
	}
	if !d.Agent {
		return nil, ErrNoAgent
	}
	return dialVsock(vmm.VsockPath(m.RunDir(appID)), agentproto.Port)
}

// dialVsock opens a connection to a guest vsock port through Firecracker's
// host-side Unix socket ("CONNECT <port>\n" -> "OK <host port>\n").
func dialVsock(uds string, port int) (net.Conn, error) {
	c, err := net.DialTimeout("unix", uds, 3*time.Second)
	if err != nil {
		return nil, fmt.Errorf("vsock: %w", err)
	}
	c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := fmt.Fprintf(c, "CONNECT %d\n", port); err != nil {
		c.Close()
		return nil, err
	}
	// Read the reply byte by byte: anything after the newline belongs to the stream.
	var line strings.Builder
	buf := make([]byte, 1)
	for line.Len() < 64 {
		if _, err := c.Read(buf); err != nil {
			c.Close()
			return nil, errors.New("the guest agent is not answering (is the VM still booting?)")
		}
		if buf[0] == '\n' {
			break
		}
		line.WriteByte(buf[0])
	}
	if !strings.HasPrefix(line.String(), "OK ") {
		c.Close()
		return nil, fmt.Errorf("vsock: %q", line.String())
	}
	c.SetDeadline(time.Time{})
	return c, nil
}
