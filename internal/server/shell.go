package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"sync"

	"golang.org/x/net/websocket"

	"firestarter/internal/agentproto"
)

// Shell WebSocket protocol (browser and CLI):
//
//	client -> server, text:   {"type":"start","rows":24,"cols":80,"cmd":["ls","-l"],"tty":true}  (first message)
//	                          {"type":"resize","rows":40,"cols":120}
//	                          {"type":"eof"}  (non-tty: stdin closed)
//	client -> server, binary: stdin
//	server -> client, binary: output
//	server -> client, text:   {"type":"exit","code":0}  or  {"type":"error","message":"..."}
type shellMsg struct {
	Type    string   `json:"type"`
	Rows    uint16   `json:"rows,omitempty"`
	Cols    uint16   `json:"cols,omitempty"`
	Cmd     []string `json:"cmd,omitempty"`
	TTY     *bool    `json:"tty,omitempty"`
	Code    int      `json:"code"`
	Message string   `json:"message,omitempty"`
}

// sameOrigin rejects cross-site WebSocket upgrades: browsers send the session
// cookie with them, and the auth middleware only checks Origin for non-GET
// requests. Clients without an Origin (the CLI sends its own URL) pass.
func sameOrigin(r *http.Request) error {
	o := r.Header.Get("Origin")
	if o == "" {
		return nil
	}
	u, err := url.Parse(o)
	if err != nil || u.Host != r.Host {
		return fmt.Errorf("cross-origin shell request from %q rejected", o)
	}
	return nil
}

func (s *Server) appShell(w http.ResponseWriter, r *http.Request) {
	if err := sameOrigin(r); err != nil {
		writeErr(w, http.StatusForbidden, err)
		return
	}
	id := r.PathValue("id")
	srv := websocket.Server{
		Handshake: func(*websocket.Config, *http.Request) error { return nil }, // origin checked above
		Handler:   func(ws *websocket.Conn) { s.shellSession(ws, id) },
	}
	srv.ServeHTTP(w, r)
}

func (s *Server) shellSession(ws *websocket.Conn, appID string) {
	defer ws.Close()
	var wmu sync.Mutex
	send := func(v any) error {
		wmu.Lock()
		defer wmu.Unlock()
		switch m := v.(type) {
		case []byte:
			return websocket.Message.Send(ws, m)
		default:
			raw, _ := json.Marshal(m)
			return websocket.Message.Send(ws, string(raw))
		}
	}
	fail := func(err error) { send(shellMsg{Type: "error", Message: err.Error()}) }

	var first string
	if err := websocket.Message.Receive(ws, &first); err != nil {
		return
	}
	var start shellMsg
	if json.Unmarshal([]byte(first), &start) != nil || start.Type != "start" {
		fail(errors.New(`the first message must be {"type":"start",...}`))
		return
	}
	agent, err := s.Deploy.DialAgent(appID)
	if err != nil {
		fail(err)
		return
	}
	defer agent.Close()
	tty := start.TTY == nil || *start.TTY
	if err := agentproto.WriteJSON(agent, agentproto.TStart, agentproto.Start{
		Cmd: start.Cmd, TTY: tty, Size: agentproto.Size{Rows: start.Rows, Cols: start.Cols},
	}); err != nil {
		fail(err)
		return
	}
	app, _ := s.Store.App(appID)
	log.Printf("shell: session on %s (%v)", app.Name, start.Cmd)

	var amu sync.Mutex
	toAgent := func(t byte, p []byte) error {
		amu.Lock()
		defer amu.Unlock()
		return agentproto.WriteFrame(agent, t, p)
	}
	// Client -> agent.
	go func() {
		defer agent.Close() // ends the agent read loop below
		for {
			var f frame
			if err := frameCodec.Receive(ws, &f); err != nil {
				return
			}
			raw := f.data
			if f.typ == websocket.BinaryFrame {
				if toAgent(agentproto.TData, raw) != nil {
					return
				}
				continue
			}
			var m shellMsg
			if json.Unmarshal(raw, &m) != nil {
				continue
			}
			switch m.Type {
			case "resize":
				p, _ := json.Marshal(agentproto.Size{Rows: m.Rows, Cols: m.Cols})
				toAgent(agentproto.TResize, p)
			case "eof":
				toAgent(agentproto.TEOF, nil)
			case "data": // text-only clients
				toAgent(agentproto.TData, []byte(m.Message))
			}
		}
	}()
	// Agent -> client.
	for {
		t, p, err := agentproto.ReadFrame(agent)
		if err != nil {
			send(shellMsg{Type: "exit", Code: -1, Message: "connection to the guest agent closed"})
			return
		}
		switch t {
		case agentproto.TData:
			if send(p) != nil {
				return
			}
		case agentproto.TExit:
			var ex agentproto.Exit
			json.Unmarshal(p, &ex)
			send(shellMsg{Type: "exit", Code: ex.Code, Message: ex.Error})
			return
		}
	}
}

// frame keeps the WebSocket frame type, which websocket.Message discards:
// binary frames are terminal input, text frames are control messages.
type frame struct {
	typ  byte
	data []byte
}

var frameCodec = websocket.Codec{
	Marshal: func(v any) ([]byte, byte, error) {
		f := v.(frame)
		return f.data, f.typ, nil
	},
	Unmarshal: func(data []byte, typ byte, v any) error {
		f := v.(*frame)
		f.typ, f.data = typ, data
		return nil
	},
}
