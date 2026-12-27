package deploy

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"firestarter/internal/store"
	"firestarter/internal/vmm"
)

// MicroVMs built by this version of FireStarter read their environment
// (plain variables and decrypted secrets) from a small read-only drive instead
// of the kernel command line, where any guest process could read it from
// /proc/cmdline and the length is limited. /firestarter-init sources the
// drive (a shell script of export lines) before starting the app.

// EnvNameRe is what an environment variable name must look like.
var EnvNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// envScript renders env as shell export lines, padded with newlines to a
// whole number of 4 KiB blocks (virtio-blk only exposes whole sectors).
func envScript(env map[string]string) ([]byte, error) {
	keys := make([]string, 0, len(env))
	for k := range env {
		if !EnvNameRe.MatchString(k) {
			return nil, fmt.Errorf("invalid environment variable name %q", k)
		}
		if strings.ContainsRune(env[k], 0) {
			return nil, fmt.Errorf("environment variable %s contains a NUL byte", k)
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString("# FireStarter environment (read-only drive)\n")
	for _, k := range keys {
		fmt.Fprintf(&b, "export %s='%s'\n", k, strings.ReplaceAll(env[k], "'", `'\''`))
	}
	out := []byte(b.String())
	const block = 4096
	if pad := (block - len(out)%block) % block; pad > 0 {
		out = append(out, []byte(strings.Repeat("\n", pad))...)
	}
	return out, nil
}

// envDrive writes the app's env drive into its run directory and returns the
// drive and a hash of its contents (part of the snapshot spec hash, so an
// environment change cold-boots instead of resuming the old environment).
func (m *Manager) envDriveIn(app store.App, env map[string]string, dir string) (vmm.Drive, string, error) {
	data, err := envScript(env)
	if err != nil {
		return vmm.Drive{}, "", err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return vmm.Drive{}, "", err
	}
	p := filepath.Join(dir, "env.drive")
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return vmm.Drive{}, "", err
	}
	if err := os.Rename(tmp, p); err != nil {
		return vmm.Drive{}, "", err
	}
	sum := sha256.Sum256(data)
	return vmm.Drive{ID: "env", Path: p, ReadOnly: true}, hex.EncodeToString(sum[:8]), nil
}

// envDevice is the guest device name of the env drive: after the root disk
// and the volumes.
func envDevice(app store.App) string { return VolumeDevice(app.Kind, len(app.Volumes)) }

// MaskSecrets returns the app with secret values replaced, for display.
func MaskSecrets(a store.App) store.App {
	if len(a.Runtime.Secrets)+len(a.Runtime.Env) == 0 {
		return a
	}
	env := make(map[string]string, len(a.Runtime.Env)+len(a.Runtime.Secrets))
	for k := range a.Runtime.Env {
		env[k] = "<secret>"
	}
	for k := range a.Runtime.Secrets {
		env[k] = "<secret>"
	}
	a.Runtime.Env = env
	return a
}
