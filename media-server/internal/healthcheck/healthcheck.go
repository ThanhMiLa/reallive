package healthcheck

import (
	"fmt"
	"net"
	"os"
	"time"
)

const (
	DefaultReadyFile   = "/tmp/media-startup-ready"
	DefaultDialTimeout = 2 * time.Second
)

var DefaultAddresses = []string{
	"127.0.0.1:1935",
	"127.0.0.1:8888",
	"127.0.0.1:9997",
}

// Check verifies that the startup readiness marker exists as a regular file
// and that every required MediaMTX TCP listener accepts connections.
func Check(readyFile string, addresses []string, timeout time.Duration) error {
	if readyFile == "" {
		readyFile = DefaultReadyFile
	}
	if len(addresses) == 0 {
		addresses = DefaultAddresses
	}
	if timeout <= 0 {
		timeout = DefaultDialTimeout
	}

	info, err := os.Stat(readyFile)
	if err != nil {
		return fmt.Errorf("readiness file missing: %w", err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("readiness path is not a regular file")
	}

	for _, addr := range addresses {
		conn, err := net.DialTimeout("tcp", addr, timeout)
		if err != nil {
			return fmt.Errorf("listener %s unavailable: %w", addr, err)
		}
		_ = conn.Close()
	}

	return nil
}
