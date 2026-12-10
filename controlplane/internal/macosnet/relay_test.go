package macosnet

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// shortDir returns a temporary directory short enough for Unix socket paths
// (104 bytes on macOS), which t.TempDir's often are not.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "mn")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func readFramed(t *testing.T, conn net.Conn) []byte {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var head [4]byte
	if _, err := io.ReadFull(conn, head[:]); err != nil {
		t.Fatalf("read length: %v", err)
	}
	frame := make([]byte, binary.BigEndian.Uint32(head[:]))
	if _, err := io.ReadFull(conn, frame); err != nil {
		t.Fatalf("read frame: %v", err)
	}
	return frame
}

func writeFramed(t *testing.T, conn net.Conn, frame []byte) {
	t.Helper()
	msg := binary.BigEndian.AppendUint32(nil, uint32(len(frame)))
	if _, err := conn.Write(append(msg, frame...)); err != nil {
		t.Fatalf("write frame: %v", err)
	}
}

func TestRelayMovesFramesBothWaysAndReconnects(t *testing.T) {
	dir := shortDir(t)
	wireLn, err := net.Listen("unix", filepath.Join(dir, "vmnet"))
	if err != nil {
		t.Fatal(err)
	}
	defer wireLn.Close()
	accepted := make(chan net.Conn, 2)
	go func() {
		for {
			c, err := wireLn.Accept()
			if err != nil {
				return
			}
			accepted <- c
		}
	}()

	r := &Relay{
		Listen: SocketPath(dir, "en13"),
		VMNet:  filepath.Join(dir, "vmnet"),
		Status: StatusPath(dir, "en13"),
		Logf:   t.Logf,
		Retry:  20 * time.Millisecond,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run: %v", err)
		}
	}()
	waitFor(t, "the relay's socket", func() bool { _, err := os.Stat(r.Listen); return err == nil })
	if s, err := ReadStatus(r.Status); err != nil || s.PID != os.Getpid() || s.Started.IsZero() {
		t.Fatalf("status %+v, %v", s, err)
	}

	// vfkit binds its own socket and connects it to the relay's.
	vm, err := net.DialUnix("unixgram",
		&net.UnixAddr{Name: filepath.Join(dir, "vfkit.sock"), Net: "unixgram"},
		&net.UnixAddr{Name: r.Listen, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	if _, err := vm.Write([]byte(vfkitHello)); err != nil {
		t.Fatal(err)
	}
	wire := <-accepted

	out := bytes.Repeat([]byte{0xab}, 1514)
	if _, err := vm.Write(out); err != nil {
		t.Fatal(err)
	}
	if got := readFramed(t, wire); !bytes.Equal(got, out) {
		t.Fatalf("the wire got %d bytes, want the 1514 sent (the hello must not pass)", len(got))
	}

	in := []byte("frame from the wire")
	writeFramed(t, wire, in)
	buf := make([]byte, 2048)
	_ = vm.SetReadDeadline(time.Now().Add(5 * time.Second))
	n, err := vm.Read(buf)
	if err != nil || !bytes.Equal(buf[:n], in) {
		t.Fatalf("the VM got %q, %v", buf[:n], err)
	}

	// socket_vmnet goes away and comes back: the relay reconnects.
	wire.Close()
	wire = <-accepted
	defer wire.Close()
	waitFor(t, "a frame over the new connection", func() bool {
		_, _ = vm.Write([]byte("again"))
		_ = wire.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
		var head [4]byte
		if _, err := io.ReadFull(wire, head[:]); err != nil {
			return false
		}
		frame := make([]byte, binary.BigEndian.Uint32(head[:]))
		_, err := io.ReadFull(wire, frame)
		return err == nil && string(frame) == "again"
	})
	if toWire, toVM, _ := r.Counts(); toWire < 2 || toVM != 1 {
		t.Fatalf("counts: %d to the wire, %d to the VM", toWire, toVM)
	}
}

func TestRelayDropsWhileSocketVMNetIsAbsent(t *testing.T) {
	dir := shortDir(t)
	r := &Relay{Listen: SocketPath(dir, "en10"), VMNet: filepath.Join(dir, "absent"), Logf: t.Logf, Retry: 20 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	waitFor(t, "the relay's socket", func() bool { _, err := os.Stat(r.Listen); return err == nil })
	vm, err := net.DialUnix("unixgram",
		&net.UnixAddr{Name: filepath.Join(dir, "vfkit.sock"), Net: "unixgram"},
		&net.UnixAddr{Name: r.Listen, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	if _, err := vm.Write([]byte("frame")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the drop", func() bool { _, _, d := r.Counts(); return d == 1 })
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
	if _, err := os.Stat(r.Listen); !os.IsNotExist(err) {
		t.Fatalf("socket left behind: %v", err)
	}
}
