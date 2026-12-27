// Package vmm launches and supervises Firecracker microVMs. VMs run in their
// own session so they survive restarts of FireStarter; on startup FireStarter reattaches
// to them by PID.
package vmm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type Spec struct {
	AppID      string
	VMID       string // process --id; default VMID(AppID)
	Key        string // supervision key; default AppID (a second VM of an app uses another key)
	Kernel     string
	Initrd     string
	Rootfs     string
	BootArgs   string
	VCPUs      int
	MemoryMB   int
	Tap        string
	MAC        string
	RateMbps   int
	SMT        bool
	TrackDirty bool
	Balloon    bool   // virtio-balloon with free page reporting
	Dir        string // runtime dir: socket, config, console log
	Volumes    []Drive
	Vsock      bool   // virtio-vsock (guest CID 3) with its host socket at Dir/v.sock
	ConfigHash string // opaque; hashed into snapshot validity, not passed to Firecracker
	Jailed     bool   // run under the jailer configured with SetJail
}

func (s Spec) key() string {
	if s.Key != "" {
		return s.Key
	}
	return s.AppID
}

func (s Spec) vmid() string {
	if s.VMID != "" {
		return s.VMID
	}
	return VMID(s.AppID)
}

// VsockPath is the host end of a VM's vsock device.
func VsockPath(dir string) string { return filepath.Join(dir, "v.sock") }

// Drive is an extra virtio-blk device. Order is preserved: for Linux guests
// the root disk is /dev/vda and volumes follow as /dev/vdb, /dev/vdc, ...
type Drive struct {
	ID       string
	Path     string
	ReadOnly bool
}

// ExitFunc is called when a supervised VM process exits.
type ExitFunc func(appID string, pid int, err error)

type Manager struct {
	bin      string
	onExit   ExitFunc
	mu       sync.Mutex
	vms      map[string]*vm
	versions map[string]string // firecracker binary -> version
	jail     *Jail
}

type vm struct {
	key     string // map key; changed by Rekey
	pid     int
	sock    string
	stopped bool // stop was requested, exit is expected
	booting bool // exits during boot are reported by Start, not onExit
	done    chan struct{}
	jail    *jailed // nil when not jailed
}

func New(bin string, onExit ExitFunc) *Manager {
	return &Manager{bin: bin, onExit: onExit, vms: map[string]*vm{}}
}

func (m *Manager) SetBinary(bin string) {
	m.mu.Lock()
	m.bin = bin
	m.mu.Unlock()
}

func VMID(appID string) string { return "firestarter-" + appID }

func ConsoleLog(dir string) string { return filepath.Join(dir, "console.log") }

func (m *Manager) config(s Spec) map[string]any {
	boot := map[string]any{"kernel_image_path": s.Kernel, "boot_args": s.BootArgs}
	if s.Initrd != "" {
		boot["initrd_path"] = s.Initrd
	}
	cfg := map[string]any{
		"boot-source": boot,
		"machine-config": map[string]any{
			"vcpu_count": max(1, s.VCPUs), "mem_size_mib": max(16, s.MemoryMB),
			"smt": s.SMT, "track_dirty_pages": s.TrackDirty,
		},
	}
	drives := []any{}
	if s.Rootfs != "" {
		drives = append(drives, map[string]any{
			"drive_id": "rootfs", "path_on_host": s.Rootfs, "is_root_device": true, "is_read_only": false,
		})
	}
	for _, d := range s.Volumes {
		drives = append(drives, map[string]any{
			"drive_id": d.ID, "path_on_host": d.Path, "is_root_device": false, "is_read_only": d.ReadOnly,
		})
	}
	cfg["drives"] = drives
	if s.Balloon {
		// Never inflated: the balloon is only the channel the guest reports
		// freed pages through; Firecracker releases them on the host.
		cfg["balloon"] = map[string]any{
			"amount_mib": 0, "deflate_on_oom": true, "stats_polling_interval_s": 0, "free_page_reporting": true,
		}
	}
	if s.Tap != "" {
		iface := map[string]any{"iface_id": "eth0", "guest_mac": s.MAC, "host_dev_name": s.Tap}
		if s.RateMbps > 0 {
			bw := map[string]any{"bandwidth": map[string]any{"size": s.RateMbps * 125000, "refill_time": 1000}}
			iface["rx_rate_limiter"], iface["tx_rate_limiter"] = bw, bw
		}
		cfg["network-interfaces"] = []any{iface}
	}
	if s.Vsock {
		cfg["vsock"] = map[string]any{"guest_cid": 3, "uds_path": VsockPath(s.Dir)}
	}
	return cfg
}

// Start boots a VM. The previous instance for the app must have been stopped.
func (m *Manager) Start(s Spec) (int, error) {
	v, err := m.launch(s, "booting", true)
	if err != nil {
		return 0, err
	}
	// Fail fast if Firecracker rejects the configuration.
	select {
	case <-v.done:
		return 0, fmt.Errorf("firecracker exited during boot, see console log")
	case <-time.After(700 * time.Millisecond):
	}
	if !m.settle(v) {
		return 0, fmt.Errorf("firecracker exited during boot, see console log")
	}
	return v.pid, nil
}

// launch starts a supervised Firecracker process, configured from the spec
// when boot is set (otherwise it waits for a snapshot to load). The VM is
// marked as booting: exits are not reported to onExit until settle is called.
func (m *Manager) launch(s Spec, what string, boot bool) (*vm, error) {
	if err := os.MkdirAll(s.Dir, 0o755); err != nil {
		return nil, err
	}
	sock := filepath.Join(s.Dir, "firecracker.sock")
	os.Remove(sock)
	os.Remove(VsockPath(s.Dir)) // Firecracker binds it and refuses an existing path
	logf, err := os.OpenFile(ConsoleLog(s.Dir), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	defer logf.Close()
	fmt.Fprintf(logf, "\n=== firestarter: %s %s at %s ===\n", what, s.vmid(), time.Now().Format(time.RFC3339))

	m.mu.Lock()
	bin, jail := m.bin, m.jail
	m.mu.Unlock()
	var cmd *exec.Cmd
	var jl *jailed
	if s.Jailed {
		if jail == nil {
			return nil, errors.New("the VM is to be jailed but the jailer is not configured")
		}
		var raw []byte
		fcArgs := []string{"--api-sock", inJailSock}
		if boot {
			raw, _ = json.MarshalIndent(m.config(inJail(s)), "", "  ")
			fcArgs = append(fcArgs, "--config-file", inJailConfig)
		}
		var jargs []string
		if jargs, jl, err = m.prepareJail(jail, bin, s, raw); err != nil {
			fmt.Fprintf(logf, "firestarter: %v\n", err)
			return nil, err
		}
		cmd = exec.Command(jargs[0], append(append(jargs[1:], "--"), fcArgs...)...)
	} else {
		args := []string{"--api-sock", sock, "--id", s.vmid()}
		if boot {
			cfgPath := filepath.Join(s.Dir, "firecracker.json")
			raw, _ := json.MarshalIndent(m.config(s), "", "  ")
			if err := os.WriteFile(cfgPath, raw, 0o600); err != nil {
				return nil, err
			}
			args = append(args, "--config-file", cfgPath)
		}
		cmd = exec.Command(bin, args...)
	}
	cmd.Dir = s.Dir
	cmd.Stdout, cmd.Stderr = logf, logf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		if jl != nil {
			jl.cleanup()
		}
		return nil, fmt.Errorf("start firecracker: %w", err)
	}
	v := &vm{key: s.key(), pid: cmd.Process.Pid, sock: sock, booting: true, done: make(chan struct{}), jail: jl}
	m.mu.Lock()
	m.vms[v.key] = v
	m.mu.Unlock()
	go func() {
		err := cmd.Wait()
		m.exited(v, err)
	}()
	return v, nil
}

// settle ends the booting phase; it reports false if the process is gone.
func (m *Manager) settle(v *vm) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	v.booting = false
	select {
	case <-v.done:
		return false
	default:
		return true
	}
}

// kill ends a VM process whose exit is expected.
func (m *Manager) kill(v *vm) {
	m.mu.Lock()
	v.stopped = true
	m.mu.Unlock()
	syscall.Kill(v.pid, syscall.SIGKILL)
	waitDone(v.done, 5*time.Second)
	m.mu.Lock()
	if cur, ok := m.vms[v.key]; ok && cur == v {
		delete(m.vms, v.key) // reattached processes are not our children
	}
	m.mu.Unlock()
}

// Rekey moves the VM supervised under key from to key to (which must be
// free): a zero-downtime deployment boots under a temporary key and takes
// over the app's key once the old VM is gone.
func (m *Manager) Rekey(from, to string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.vms[from]
	if !ok {
		return fmt.Errorf("no vm under %s", from)
	}
	if _, busy := m.vms[to]; busy {
		return fmt.Errorf("a vm is still running under %s", to)
	}
	delete(m.vms, from)
	v.key = to
	m.vms[to] = v
	return nil
}

// Kill ends the VM under key immediately.
func (m *Manager) Kill(key string) {
	m.mu.Lock()
	v, ok := m.vms[key]
	m.mu.Unlock()
	if ok {
		m.kill(v)
	}
}

// Snapshot pauses the VM, writes its full state and memory to the given files
// and ends the process. If writing fails the VM is resumed and keeps running.
func (m *Manager) Snapshot(appID, statePath, memPath string) error {
	m.mu.Lock()
	v, ok := m.vms[appID]
	m.mu.Unlock()
	if !ok {
		return errors.New("vm is not running")
	}
	if err := apiPatch(v.sock, "/vm", `{"state":"Paused"}`); err != nil {
		return fmt.Errorf("pause: %w", err)
	}
	fcState, fcMem := statePath, memPath
	if v.jail != nil { // written inside the chroot, then moved out
		fcState, fcMem = inJailState, inJailMem
	}
	body, _ := json.Marshal(map[string]any{"snapshot_type": "Full", "snapshot_path": fcState, "mem_file_path": fcMem})
	resume := func(err error) error {
		if rerr := apiPatch(v.sock, "/vm", `{"state":"Resumed"}`); rerr != nil {
			err = fmt.Errorf("%w (and resuming failed: %v)", err, rerr)
		}
		return err
	}
	if err := apiDoTimeout(v.sock, http.MethodPut, "/snapshot/create", string(body), 10*time.Minute); err != nil {
		return fmt.Errorf("create snapshot: %w", resume(err))
	}
	if v.jail != nil {
		for _, f := range [][2]string{{inJailState, statePath}, {inJailMem, memPath}} {
			if err := moveFile(filepath.Join(v.jail.root, f[0]), f[1]); err != nil {
				return fmt.Errorf("move snapshot out of the jail: %w", resume(err))
			}
		}
	}
	m.kill(v)
	return nil
}

// Restore starts Firecracker and loads a snapshot made by Snapshot. Devices
// must be where they were: the same tap name and drive paths.
func (m *Manager) Restore(s Spec, statePath, memPath string) (int, error) {
	v, err := m.launch(s, "resuming from snapshot", false)
	if err != nil {
		return 0, err
	}
	fail := func(err error) (int, error) {
		m.kill(v)
		return 0, err
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(v.sock); err == nil {
			break
		}
		select {
		case <-v.done:
			return 0, errors.New("firecracker exited before loading the snapshot, see console log")
		default:
		}
		if time.Now().After(deadline) {
			return fail(errors.New("firecracker API socket did not appear"))
		}
		time.Sleep(10 * time.Millisecond)
	}
	fcState, fcMem := statePath, memPath
	if v.jail != nil {
		fcState, fcMem = inJailState, inJailMem
		for _, f := range [][2]string{{statePath, inJailState}, {memPath, inJailMem}} {
			if err := place(f[0], filepath.Join(v.jail.root, f[1]), true, v.jail.uid); err != nil {
				return fail(fmt.Errorf("snapshot into the jail: %w", err))
			}
		}
	}
	body, _ := json.Marshal(map[string]any{
		"snapshot_path": fcState,
		"mem_backend":   map[string]any{"backend_type": "File", "backend_path": fcMem},
		"resume_vm":     true,
	})
	if err := apiDoTimeout(v.sock, http.MethodPut, "/snapshot/load", string(body), 2*time.Minute); err != nil {
		return fail(fmt.Errorf("load snapshot: %w", err))
	}
	if !m.settle(v) {
		return 0, errors.New("firecracker exited after loading the snapshot, see console log")
	}
	return v.pid, nil
}

// Version reports the Firecracker version; snapshots only load into the
// version that wrote them.
func (m *Manager) Version() string {
	m.mu.Lock()
	bin := m.bin
	if m.versions == nil {
		m.versions = map[string]string{}
	}
	ver, ok := m.versions[bin]
	m.mu.Unlock()
	if ok {
		return ver
	}
	out, err := exec.Command(bin, "--version").Output()
	if err != nil {
		return ""
	}
	ver = strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0])
	m.mu.Lock()
	m.versions[bin] = ver
	m.mu.Unlock()
	return ver
}

func (m *Manager) exited(v *vm, err error) {
	m.mu.Lock()
	key := v.key
	if cur, ok := m.vms[key]; ok && cur == v {
		delete(m.vms, key)
	}
	m.mu.Unlock()
	if v.jail != nil {
		v.jail.cleanup()
	}
	m.mu.Lock() // decided together with done, which settle checks
	expected := v.stopped || v.booting
	close(v.done)
	m.mu.Unlock()
	if !expected && m.onExit != nil {
		m.onExit(key, v.pid, err)
	}
}

// Reattach resumes supervision of a VM started by a previous FireStarter process.
func (m *Manager) Reattach(appID string, pid int, dir string) bool {
	if pid <= 0 {
		return false
	}
	id := ""
	// The second zero-downtime slot runs as <id>-b; "watcher-" is from before
	// the rename to FireStarter.
	for _, cand := range []string{VMID(appID), VMID(appID) + "-b", "watcher-" + appID} {
		if processMatches(pid, cand) {
			id = cand
			break
		}
	}
	if id == "" {
		return false
	}
	v := &vm{key: appID, pid: pid, sock: filepath.Join(dir, "firecracker.sock"), done: make(chan struct{}), jail: findJail(dir)}
	m.mu.Lock()
	m.vms[appID] = v
	m.mu.Unlock()
	go func() {
		for processMatches(pid, id) {
			time.Sleep(2 * time.Second)
		}
		m.exited(v, errors.New("process exited"))
	}()
	return true
}

func processMatches(pid int, id string) bool {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
	if err != nil {
		return false
	}
	args := strings.Split(string(raw), "\x00")
	for i, a := range args {
		if a == "--id" && i+1 < len(args) && args[i+1] == id {
			return true
		}
	}
	return false
}

func (m *Manager) PID(appID string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	if v, ok := m.vms[appID]; ok {
		return v.pid
	}
	return 0
}

func (m *Manager) Running() map[string]int {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]int{}
	for id, v := range m.vms {
		out[id] = v.pid
	}
	return out
}

// Stop shuts a VM down: Ctrl+Alt+Del for Linux guests, then SIGTERM, then SIGKILL.
func (m *Manager) Stop(appID string, grace time.Duration) error {
	m.mu.Lock()
	v, ok := m.vms[appID]
	if ok {
		v.stopped = true
	}
	m.mu.Unlock()
	if !ok {
		return nil
	}
	_ = apiPut(v.sock, "/actions", `{"action_type":"SendCtrlAltDel"}`)
	if waitDone(v.done, grace) {
		return nil
	}
	syscall.Kill(v.pid, syscall.SIGTERM)
	if waitDone(v.done, 3*time.Second) {
		return nil
	}
	syscall.Kill(v.pid, syscall.SIGKILL)
	if waitDone(v.done, 5*time.Second) {
		return nil
	}
	return fmt.Errorf("vm %s (pid %d) did not exit", appID, v.pid)
}

// Pause / Resume use Firecracker's VM state API.
func (m *Manager) Pause(appID string) error  { return m.setState(appID, "Paused") }
func (m *Manager) Resume(appID string) error { return m.setState(appID, "Resumed") }

func (m *Manager) setState(appID, state string) error {
	m.mu.Lock()
	v, ok := m.vms[appID]
	m.mu.Unlock()
	if !ok {
		return errors.New("vm is not running")
	}
	return apiPatch(v.sock, "/vm", fmt.Sprintf(`{"state":%q}`, state))
}

func waitDone(ch chan struct{}, d time.Duration) bool {
	select {
	case <-ch:
		return true
	case <-time.After(d):
		return false
	}
}

func client(sock string) *http.Client {
	return &http.Client{
		Timeout: 3 * time.Second,
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sock)
		}},
	}
}

func apiPut(sock, path, body string) error   { return apiDo(sock, http.MethodPut, path, body) }
func apiPatch(sock, path, body string) error { return apiDo(sock, http.MethodPatch, path, body) }

func apiDo(sock, method, path, body string) error {
	return apiDoTimeout(sock, method, path, body, 3*time.Second)
}

func apiDoTimeout(sock, method, path, body string, timeout time.Duration) error {
	req, _ := http.NewRequest(method, "http://localhost"+path, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	c := client(sock)
	c.Timeout = timeout
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		var e struct {
			FaultMessage string `json:"fault_message"`
		}
		json.NewDecoder(resp.Body).Decode(&e)
		return fmt.Errorf("firecracker %s %s: %s", method, path, e.FaultMessage)
	}
	return nil
}
