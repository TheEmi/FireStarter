package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sync"
	"syscall"

	"golang.org/x/net/websocket"
	"golang.org/x/sys/unix"
)

// shell opens /api/apps/{id}/shell. With tty, the local terminal is put in
// raw mode and resizes are forwarded; without, stdin is streamed and closed
// with an eof message. It returns the remote exit code.
func (c *client) shell(appID string, argv []string, tty bool) int {
	wsu, origin, err := c.wsURL("/api/apps/" + appID + "/shell")
	if err != nil {
		die("%v", err)
	}
	cfg, err := websocket.NewConfig(wsu, origin)
	if err != nil {
		die("%v", err)
	}
	cfg.Header.Set("Authorization", "Bearer "+c.cfg.Token)
	ws, err := websocket.DialConfig(cfg)
	if err != nil {
		die("shell: %v", err)
	}
	defer ws.Close()

	in := int(os.Stdin.Fd())
	isTTY := tty && isTerminal(in)
	rows, cols := 24, 80
	if isTTY {
		if ws, err := unix.IoctlGetWinsize(int(os.Stdout.Fd()), unix.TIOCGWINSZ); err == nil {
			rows, cols = int(ws.Row), int(ws.Col)
		}
	}
	var wmu sync.Mutex
	sendText := func(v any) error {
		raw, _ := json.Marshal(v)
		wmu.Lock()
		defer wmu.Unlock()
		return websocket.Message.Send(ws, string(raw))
	}
	sendBin := func(p []byte) error {
		wmu.Lock()
		defer wmu.Unlock()
		return websocket.Message.Send(ws, p)
	}
	ttyFlag := tty
	if err := sendText(map[string]any{"type": "start", "rows": rows, "cols": cols, "cmd": argv, "tty": ttyFlag}); err != nil {
		die("shell: %v", err)
	}

	if isTTY {
		restore, err := makeRaw(in)
		if err == nil {
			defer restore()
		}
		winch := make(chan os.Signal, 1)
		signal.Notify(winch, syscall.SIGWINCH)
		defer signal.Stop(winch)
		go func() {
			for range winch {
				if w, err := unix.IoctlGetWinsize(int(os.Stdout.Fd()), unix.TIOCGWINSZ); err == nil {
					sendText(map[string]any{"type": "resize", "rows": w.Row, "cols": w.Col})
				}
			}
		}()
	}

	// stdin -> server
	go func() {
		buf := make([]byte, 32<<10)
		for {
			n, err := os.Stdin.Read(buf)
			if n > 0 {
				if sendBin(buf[:n]) != nil {
					return
				}
			}
			if err != nil {
				if err == io.EOF && !isTTY {
					sendText(map[string]any{"type": "eof"})
				}
				return
			}
		}
	}()

	// server -> stdout
	for {
		var f wsFrame
		if err := wsFrameCodec.Receive(ws, &f); err != nil {
			fmt.Fprintln(os.Stderr, "\r\nfirestarter: shell connection closed")
			return 255
		}
		if f.typ == websocket.BinaryFrame {
			os.Stdout.Write(f.data)
			continue
		}
		var m struct {
			Type    string `json:"type"`
			Code    int    `json:"code"`
			Message string `json:"message"`
		}
		if json.Unmarshal(f.data, &m) != nil {
			continue
		}
		switch m.Type {
		case "exit":
			if m.Message != "" && m.Code != 0 {
				fmt.Fprintf(os.Stderr, "\r\nfirestarter: %s\n", m.Message)
			}
			if m.Code < 0 {
				return 255
			}
			return m.Code
		case "error":
			if isTTY {
				fmt.Fprint(os.Stderr, "\r")
			}
			fmt.Fprintf(os.Stderr, "firestarter: %s\n", m.Message)
			return 255
		}
	}
}

type wsFrame struct {
	typ  byte
	data []byte
}

var wsFrameCodec = websocket.Codec{
	Marshal: func(v any) ([]byte, byte, error) { f := v.(wsFrame); return f.data, f.typ, nil },
	Unmarshal: func(data []byte, typ byte, v any) error {
		f := v.(*wsFrame)
		f.typ, f.data = typ, data
		return nil
	},
}

func isTerminal(fd int) bool {
	_, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	return err == nil
}

// makeRaw puts the terminal in raw mode (as cfmakeraw) and returns a restore func.
func makeRaw(fd int) (func(), error) {
	old, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		return nil, err
	}
	t := *old
	t.Iflag &^= unix.IGNBRK | unix.BRKINT | unix.PARMRK | unix.ISTRIP | unix.INLCR | unix.IGNCR | unix.ICRNL | unix.IXON
	t.Oflag &^= unix.OPOST
	t.Lflag &^= unix.ECHO | unix.ECHONL | unix.ICANON | unix.ISIG | unix.IEXTEN
	t.Cflag &^= unix.CSIZE | unix.PARENB
	t.Cflag |= unix.CS8
	t.Cc[unix.VMIN], t.Cc[unix.VTIME] = 1, 0
	if err := unix.IoctlSetTermios(fd, unix.TCSETS, &t); err != nil {
		return nil, err
	}
	return func() { unix.IoctlSetTermios(fd, unix.TCSETS, old) }, nil
}

// noEcho turns off echo for reading a secret.
func noEcho(fd int) (func(), error) {
	old, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		return nil, err
	}
	t := *old
	t.Lflag &^= unix.ECHO
	t.Lflag |= unix.ICANON | unix.ISIG
	if err := unix.IoctlSetTermios(fd, unix.TCSETS, &t); err != nil {
		return nil, err
	}
	return func() { unix.IoctlSetTermios(fd, unix.TCSETS, old) }, nil
}
