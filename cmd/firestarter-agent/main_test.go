//go:build linux

package main

import (
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"

	"firestarter/internal/agentproto"
)

// exchange runs a session over an in-memory pipe and collects its output.
func exchange(t *testing.T, st agentproto.Start, input []byte, sendEOF bool) (string, agentproto.Exit) {
	t.Helper()
	host, guest := net.Pipe()
	go session(guest)
	defer host.Close()
	host.SetDeadline(time.Now().Add(10 * time.Second))
	if err := agentproto.WriteJSON(host, agentproto.TStart, st); err != nil {
		t.Fatal(err)
	}
	go func() {
		if input != nil {
			agentproto.WriteFrame(host, agentproto.TData, input)
		}
		if sendEOF {
			agentproto.WriteFrame(host, agentproto.TEOF, nil)
		}
	}()
	var out strings.Builder
	for {
		typ, p, err := agentproto.ReadFrame(host)
		if err != nil {
			t.Fatalf("read: %v (output so far %q)", err, out.String())
		}
		switch typ {
		case agentproto.TData:
			out.Write(p)
		case agentproto.TExit:
			var ex agentproto.Exit
			json.Unmarshal(p, &ex)
			return out.String(), ex
		}
	}
}

func TestPipeSession(t *testing.T) {
	out, ex := exchange(t, agentproto.Start{Cmd: []string{"/bin/sh", "-c", "cat; echo err >&2; exit 3"}}, []byte("hello\n"), true)
	if ex.Code != 3 || !strings.Contains(out, "hello") || !strings.Contains(out, "err") {
		t.Fatalf("out %q exit %+v", out, ex)
	}
}

func TestTTYSession(t *testing.T) {
	st := agentproto.Start{TTY: true, Cmd: []string{"/bin/sh"}, Size: agentproto.Size{Rows: 33, Cols: 101}, Env: []string{"FOO=bar"}}
	out, ex := exchange(t, st, []byte("tty; stty size; echo \"v=$FOO\"; exit 7\n"), false)
	if ex.Code != 7 || !strings.Contains(out, "/dev/pts/") || !strings.Contains(out, "33 101") || !strings.Contains(out, "v=bar") {
		t.Fatalf("out %q exit %+v", out, ex)
	}
}

func TestMissingCommand(t *testing.T) {
	_, ex := exchange(t, agentproto.Start{Cmd: []string{"/nonexistent/x"}}, nil, true)
	if ex.Code != -1 || ex.Error == "" {
		t.Fatalf("exit %+v", ex)
	}
}
