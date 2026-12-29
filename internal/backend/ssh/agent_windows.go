package ssh

import (
	"context"
	"net"

	"github.com/Microsoft/go-winio"
)

// dialSystemAgent connects to the native Windows OpenSSH agent service.
func dialSystemAgent(ctx context.Context) (net.Conn, error) {
	return winio.DialPipeContext(ctx, `\\.\pipe\openssh-ssh-agent`)
}
