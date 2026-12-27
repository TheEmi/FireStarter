// Package agentproto is the wire protocol between FireStarter and the guest
// agent inside microVMs (cmd/firestarter-agent), carried over virtio-vsock.
//
// A connection starts with a Start frame from the host. Then data frames flow
// both ways (stdin to the guest, terminal output back), the host may send
// Resize frames, and the guest ends with an Exit frame.
//
// Frame: 1 byte type, 4 bytes big-endian payload length, payload.
package agentproto

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// Port is the vsock port the agent listens on.
const Port = 52

const (
	TStart  byte = 1 // host -> guest: JSON Start
	TData   byte = 2 // both: raw bytes (stdin / output)
	TResize byte = 3 // host -> guest: JSON Size
	TExit   byte = 4 // guest -> host: JSON Exit
	TEOF    byte = 5 // host -> guest: stdin closed (non-tty sessions)
)

const MaxFrame = 1 << 20

type Start struct {
	Cmd  []string `json:"cmd,omitempty"` // empty: the guest's login shell
	TTY  bool     `json:"tty"`
	Env  []string `json:"env,omitempty"` // extra KEY=value
	Size Size     `json:"size"`
}

type Size struct {
	Rows uint16 `json:"rows"`
	Cols uint16 `json:"cols"`
}

type Exit struct {
	Code  int    `json:"code"`
	Error string `json:"error,omitempty"`
}

func WriteFrame(w io.Writer, t byte, p []byte) error {
	if len(p) > MaxFrame {
		return errors.New("frame too large")
	}
	hdr := [5]byte{t}
	binary.BigEndian.PutUint32(hdr[1:], uint32(len(p)))
	// One write per frame keeps frames from concurrent writers intact as long
	// as callers serialise (both ends use a mutex).
	buf := make([]byte, 0, 5+len(p))
	buf = append(append(buf, hdr[:]...), p...)
	_, err := w.Write(buf)
	return err
}

func WriteJSON(w io.Writer, t byte, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return WriteFrame(w, t, raw)
}

func ReadFrame(r io.Reader) (byte, []byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(hdr[1:])
	if n > MaxFrame {
		return 0, nil, fmt.Errorf("frame of %d bytes is too large", n)
	}
	p := make([]byte, n)
	if _, err := io.ReadFull(r, p); err != nil {
		return 0, nil, err
	}
	return hdr[0], p, nil
}
