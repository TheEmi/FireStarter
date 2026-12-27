//go:build linux

package main

import (
	"bufio"
	"fmt"
	"log"
	"net"
	"os"
	"strings"
)

// serveUnix imitates the host side of Firecracker's vsock device on a Unix
// socket ("CONNECT <port>\n" -> "OK <port>\n"), so the host stack (server,
// CLI) can be tested against a real agent without a VM:
//
//	FIRESTARTER_AGENT_UNIX=/path/v.sock firestarter-agent
func serveUnix(path string) {
	os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		log.Fatal(err)
	}
	for {
		c, err := ln.Accept()
		if err != nil {
			log.Fatal(err)
		}
		go func(c net.Conn) {
			r := bufio.NewReader(c)
			line, err := r.ReadString('\n')
			if err != nil || !strings.HasPrefix(line, "CONNECT ") {
				c.Close()
				return
			}
			fmt.Fprintf(c, "OK 1073741824\n")
			if r.Buffered() > 0 {
				log.Printf("client sent data before the handshake reply")
			}
			session(c)
		}(c)
	}
}
