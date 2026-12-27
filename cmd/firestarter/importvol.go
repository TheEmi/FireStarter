package main

import (
	"archive/zip"
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"firestarter/internal/storage"
	"firestarter/internal/store"
)

// importVolume implements `firestarter import-volume [--yes] APP VOLUME SOURCE`:
// it replaces the contents of an app's volume with a directory or a .zip
// (e.g. a game server folder from another machine). The app must be stopped.
func importVolume(dataDir string, args []string) {
	fs := flag.NewFlagSet("import-volume", flag.ExitOnError)
	yes := fs.Bool("yes", false, "don't ask before replacing the volume's contents")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: sudo firestarter [-data DIR] import-volume [--yes] APP VOLUME FOLDER|FILE.zip")
	}
	fs.Parse(args)
	if fs.NArg() != 3 {
		fs.Usage()
		os.Exit(2)
	}
	appRef, volRef, src := fs.Arg(0), fs.Arg(1), fs.Arg(2)

	st, err := store.Open(filepath.Join(dataDir, "firestarter.db"))
	if err != nil {
		fail(fmt.Errorf("open database: %w (pass -data <dir>)", err))
	}
	defer st.Close()
	app, err := findApp(st, appRef)
	if err != nil {
		fail(err)
	}
	var vol *store.Volume
	for i, v := range app.Volumes {
		if v.ID == volRef || strings.EqualFold(v.Name, volRef) {
			vol = &app.Volumes[i]
		}
	}
	if vol == nil {
		names := []string{}
		for _, v := range app.Volumes {
			names = append(names, v.Name)
		}
		fail(fmt.Errorf("app %s has no volume %q (it has: %s); add one under Storage first", app.Name, volRef, strings.Join(names, ", ")))
	}
	if vmRunning(app) {
		fail(fmt.Errorf("%s is running: stop it first (firestarter stop %s)", app.Name, app.Name))
	}

	// A zip is unpacked next to the volumes (same filesystem, root-only).
	dir := src
	fi, err := os.Stat(src)
	if err != nil {
		fail(err)
	}
	if !fi.IsDir() {
		if !strings.EqualFold(filepath.Ext(src), ".zip") {
			fail(errors.New("the source must be a folder or a .zip file"))
		}
		tmp, err := os.MkdirTemp(filepath.Join(dataDir, "volumes"), ".import-")
		if err != nil {
			if err = os.MkdirAll(filepath.Join(dataDir, "volumes"), 0o700); err == nil {
				tmp, err = os.MkdirTemp(filepath.Join(dataDir, "volumes"), ".import-")
			}
			if err != nil {
				fail(err)
			}
		}
		defer os.RemoveAll(tmp)
		fmt.Printf("unpacking %s\n", filepath.Base(src))
		if dir, err = unzip(src, tmp); err != nil {
			fail(err)
		}
	}
	used := storage.DirSize(dir)
	fmt.Printf("%s → volume %s of %s (mounted at %s, %d MiB; files: %d MiB)\n", dir, vol.Name, app.Name, vol.MountPath, vol.SizeMB, used>>20)
	if used > int64(vol.SizeMB)<<20*9/10 {
		fail(fmt.Errorf("the files need about %d MiB but the volume is %d MiB: make it bigger under Storage first", used>>20, vol.SizeMB))
	}
	target := storage.VolumePath(dataDir, app.ID, vol.ID)
	if _, err := os.Stat(target); err == nil && !*yes {
		fmt.Printf("This replaces everything on volume %s. Continue? [y/N] ", vol.Name)
		ans, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		if a := strings.ToLower(strings.TrimSpace(ans)); a != "y" && a != "yes" {
			fmt.Println("cancelled")
			return
		}
	}
	tmpImg := target + ".import"
	os.Remove(tmpImg)
	if err := storage.CreateVolumeFrom(tmpImg, vol.SizeMB, vol.Name, vol.Preallocate, dir); err != nil {
		fail(err)
	}
	// The app may have been started meanwhile: never swap a disk under a VM.
	if a, err := st.App(app.ID); err == nil && vmRunning(a) {
		os.Remove(tmpImg)
		fail(fmt.Errorf("%s was started during the import; stop it and run the import again", app.Name))
	}
	if err := os.Rename(tmpImg, target); err != nil {
		os.Remove(tmpImg)
		fail(err)
	}
	fmt.Printf("done: start %s and the files are in %s\n", app.Name, vol.MountPath)
}

func findApp(st *store.Store, ref string) (store.App, error) {
	if a, err := st.App(ref); err == nil {
		return a, nil
	}
	apps, err := st.Apps()
	if err != nil {
		return store.App{}, err
	}
	for _, a := range apps {
		if strings.EqualFold(a.Name, ref) {
			return a, nil
		}
	}
	return store.App{}, fmt.Errorf("no app %q", ref)
}

// vmRunning reports whether the app's Firecracker process is alive.
func vmRunning(a store.App) bool {
	if a.PID <= 0 {
		return false
	}
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(a.PID) + "/cmdline")
	return err == nil && strings.Contains(string(raw), "firestarter-"+a.ID)
}

// unzip extracts a zip into dir through os.Root, so no entry can land outside
// it, and returns the folder to import: the single top-level folder that
// Windows' "Compressed (zipped) folder" puts everything in, or dir itself.
func unzip(file, dir string) (string, error) {
	zr, err := zip.OpenReader(file)
	if err != nil {
		return "", err
	}
	defer zr.Close()
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	tops := map[string]bool{}
	for _, f := range zr.File {
		name := path.Clean(strings.ReplaceAll(f.Name, `\`, "/")) // Windows tools may use backslashes
		if name == "." || !filepath.IsLocal(name) {
			return "", fmt.Errorf("unsafe path in the zip: %q", f.Name)
		}
		tops[strings.SplitN(name, "/", 2)[0]] = true
		mode := f.Mode()
		switch {
		case mode.IsDir():
			if err := root.MkdirAll(name, 0o755); err != nil {
				return "", err
			}
			continue
		case !mode.IsRegular():
			continue // symlinks and devices are not unpacked
		}
		if d := path.Dir(name); d != "." {
			if err := root.MkdirAll(d, 0o755); err != nil {
				return "", err
			}
		}
		perm := os.FileMode(0o644)
		if mode.Perm()&0o111 != 0 {
			perm = 0o755
		}
		if err := extractOne(root, f, name, perm); err != nil {
			return "", err
		}
	}
	if len(tops) == 1 {
		for t := range tops {
			if fi, err := root.Stat(t); err == nil && fi.IsDir() {
				return filepath.Join(dir, t), nil
			}
		}
	}
	return dir, nil
}

func extractOne(root *os.Root, f *zip.File, name string, perm os.FileMode) error {
	in, err := f.Open()
	if err != nil {
		return fmt.Errorf("%s: %w", f.Name, err)
	}
	defer in.Close()
	out, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return fmt.Errorf("%s: %w", f.Name, err)
	}
	return out.Close()
}
