//go:build !windows

package ssh

import (
	"context"
	"errors"
	"net"
	"os"
)

// dialSystemAgent connects to the agent named by SSH_AUTH_SOCK in the daemon environment.
func dialSystemAgent(ctx context.Context) (net.Conn, error) {
	socket := os.Getenv("SSH_AUTH_SOCK")
	if socket == "" {
		return nil, errors.New("SSH_AUTH_SOCK is not set")
	}
	var dialer net.Dialer
	return dialer.DialContext(ctx, "unix", socket)
}
