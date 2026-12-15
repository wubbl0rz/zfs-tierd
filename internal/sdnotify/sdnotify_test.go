package sdnotify

import (
	"net"
	"path/filepath"
	"testing"
	"time"
)

// listen opens a datagram socket like systemd's notify socket.
func listen(t *testing.T) (string, *net.UnixConn) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "notify")
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return path, conn
}

func recv(t *testing.T, conn *net.UnixConn) string {
	t.Helper()
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 4096)
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	return string(buf[:n])
}

func TestMessages(t *testing.T) {
	path, conn := listen(t)
	t.Setenv(Env, path)
	n, err := FromEnv()
	if err != nil || n == nil {
		t.Fatalf("FromEnv: %v %v", n, err)
	}
	defer n.Close()
	n.Ready()
	n.Status("idle, next run 02:00")
	n.Status("idle, next run 02:00") // repeated: not sent
	n.Status("moving tiertest/data\n412.0 MiB / 1.5 GiB")
	n.Stopping()
	for _, want := range []string{"READY=1", "STATUS=idle, next run 02:00",
		"STATUS=moving tiertest/data 412.0 MiB / 1.5 GiB", "STOPPING=1"} {
		if got := recv(t, conn); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

func TestUnset(t *testing.T) {
	t.Setenv(Env, "")
	n, err := FromEnv()
	if n != nil || err != nil {
		t.Fatalf("got %v %v", n, err)
	}
	// The nil Notifier is a no-op.
	if n.Ready() != nil || n.Status("x") != nil || n.Stopping() != nil || n.Close() != nil {
		t.Fatal("nil Notifier failed")
	}
}

func TestBadAddress(t *testing.T) {
	if _, err := Dial("relative/path"); err == nil {
		t.Fatal("relative path accepted")
	}
}
