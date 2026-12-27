//go:build linux

package main

import (
	"encoding/json"
	"time"
)

func jsonUnmarshal(p []byte, v any) error { return json.Unmarshal(p, v) }

func timeAfter() <-chan time.Time { return time.After(500 * time.Millisecond) }
