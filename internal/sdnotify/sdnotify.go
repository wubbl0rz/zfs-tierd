// Package sdnotify implements the systemd notification protocol
// (sd_notify(3)): datagrams like "READY=1" to the unix socket named in
// $NOTIFY_SOCKET. Without that variable every call is a no-op.
package sdnotify

import (
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
)

// Env is the variable systemd sets for Type=notify services.
const Env = "NOTIFY_SOCKET"

// Notifier sends notifications. The nil Notifier does nothing, so callers
// need no checks.
type Notifier struct {
	mu     sync.Mutex
	conn   *net.UnixConn
	status string // last STATUS= sent
}

// FromEnv connects to $NOTIFY_SOCKET and unsets it, so child processes
// (zfs, zdb) do not inherit it. It returns nil (a no-op Notifier) when the
// variable is unset.
func FromEnv() (*Notifier, error) {
	path := os.Getenv(Env)
	if path == "" {
		return nil, nil
	}
	os.Unsetenv(Env)
	return Dial(path)
}

// Dial connects to the socket at path; a leading "@" names an abstract
// socket.
func Dial(path string) (*Notifier, error) {
	if !strings.HasPrefix(path, "/") && !strings.HasPrefix(path, "@") {
		return nil, fmt.Errorf("%s: unsupported socket address %q", Env, path)
	}
	name := path
	if strings.HasPrefix(name, "@") {
		name = "\x00" + name[1:]
	}
	conn, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: name, Net: "unixgram"})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", Env, err)
	}
	return &Notifier{conn: conn}, nil
}

// Send sends one notification, e.g. "READY=1" or several lines.
func (n *Notifier) Send(state string) error {
	if n == nil {
		return nil
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	_, err := n.conn.Write([]byte(state))
	return err
}

// Ready tells systemd that start-up is complete.
func (n *Notifier) Ready() error { return n.Send("READY=1") }

// Stopping tells systemd that the service is shutting down.
func (n *Notifier) Stopping() error { return n.Send("STOPPING=1") }

// Status sets the line `systemctl status` shows. Repeating the last
// status sends nothing.
func (n *Notifier) Status(s string) error {
	if n == nil {
		return nil
	}
	n.mu.Lock()
	if s == n.status {
		n.mu.Unlock()
		return nil
	}
	n.status = s
	n.mu.Unlock()
	// Newlines would start a new assignment.
	return n.Send("STATUS=" + strings.ReplaceAll(s, "\n", " "))
}

// Close closes the socket.
func (n *Notifier) Close() error {
	if n == nil {
		return nil
	}
	return n.conn.Close()
}
