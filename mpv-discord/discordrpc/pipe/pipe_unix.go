//go:build !windows

package pipe

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"time"
)

// GetPipeSocket dials the first live Discord IPC socket.
//
// The client binds the first *free* index at startup, so a stale socket file
// left behind by a client that exited uncleanly shifts the live client to a
// higher index. Hardcoding discord-ipc-0 therefore fails whenever any stale
// file occupies index 0 — scan 0..9 instead and skip files that exist but
// refuse connections.
func GetPipeSocket() (net.Conn, error) {
	tempdir := os.Getenv("XDG_RUNTIME_DIR")
	if tempdir == "" {
		tempdir = os.TempDir()
	}
	var firstErr error
	for i := 0; i < 10; i++ {
		name := fmt.Sprintf("discord-ipc-%d", i)
		// Discord's snap packaging isolates its sockets in a subdirectory
		for _, path := range []string{
			filepath.Join(tempdir, name),
			filepath.Join(tempdir, "snap.discord", name),
		} {
			if _, err := os.Stat(path); err != nil {
				continue
			}
			conn, err := net.DialTimeout("unix", path, time.Second)
			if err == nil {
				return conn, nil
			}
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	if firstErr == nil {
		firstErr = os.ErrNotExist
	}
	return nil, firstErr
}