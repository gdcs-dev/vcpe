// Package macosnet gives the Podman machine on macOS a NIC on each Mac
// adapter that a deployment's macvlan or ipvlan networks name as parent.
//
// The machine is a vfkit VM. A NIC there is a virtio-net device whose frames
// vfkit sends, one datagram each, to a Unix socket (vfkit's
// virtio-net,unixSocketPath). socket_vmnet, a root daemon installed once per
// adapter, bridges an adapter with vmnet.framework and speaks a stream of
// frames each led by its length (4 bytes, big-endian). The relay here moves
// frames between the two. vcpe up runs one per adapter as a launchd agent
// (Ensure); the vfkit wrapper adds the NICs when the machine boots.
package macosnet

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

// vfkitHello is what vfkit sends when it connects its socket.
const vfkitHello = "VFKT"

// maxFrame bounds a frame from socket_vmnet; vmnet's frames are at most an
// MTU of 1500 plus the Ethernet header, far below this.
const maxFrame = 65535

// Status is what a relay writes beside its socket when it starts, so vcpe up
// can tell whether the VM's NIC predates it.
type Status struct {
	PID     int       `json:"pid"`
	Started time.Time `json:"started"`
}

// Relay moves frames between a vfkit NIC's datagram socket and an adapter's
// socket_vmnet stream.
type Relay struct {
	Listen string // the datagram socket vfkit connects to
	VMNet  string // socket_vmnet's socket for the adapter
	Status string // where to write Status; empty for none
	Logf   func(format string, args ...any)
	Retry  time.Duration // between attempts to reach socket_vmnet; 2 s if 0
	Report time.Duration // between counter lines; 60 s if 0

	toWire, toVM, dropped atomic.Uint64

	mu   sync.Mutex
	peer *net.UnixAddr // vfkit's socket, learnt from its datagrams
	wire net.Conn      // socket_vmnet, nil while unreachable
}

func (r *Relay) logf(format string, args ...any) {
	if r.Logf != nil {
		r.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

// Run serves until ctx ends or the datagram socket fails.
func (r *Relay) Run(ctx context.Context) error {
	if err := os.Remove(r.Listen); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove old socket: %w", err)
	}
	vm, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: r.Listen, Net: "unixgram"})
	if err != nil {
		return fmt.Errorf("listen %s: %w", r.Listen, err)
	}
	defer vm.Close()
	defer os.Remove(r.Listen)
	_ = vm.SetReadBuffer(4 << 20)
	_ = vm.SetWriteBuffer(1 << 20)
	if r.Status != "" {
		if err := writeStatus(r.Status, Status{PID: os.Getpid(), Started: time.Now()}); err != nil {
			return err
		}
	}
	r.logf("relay: %s <-> %s", r.Listen, r.VMNet)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() { <-ctx.Done(); vm.Close() }()
	go r.connectLoop(ctx, vm)
	go r.reportLoop(ctx)

	buf := make([]byte, 4+maxFrame)
	for {
		n, from, err := vm.ReadFromUnix(buf[4:])
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("read from the VM: %w", err)
		}
		if from != nil && from.Name != "" {
			r.mu.Lock()
			if r.peer == nil || r.peer.Name != from.Name {
				r.logf("relay: the VM is %s", from.Name)
				r.peer = from
			}
			r.mu.Unlock()
		}
		if n == len(vfkitHello) && string(buf[4:4+n]) == vfkitHello {
			continue
		}
		binary.BigEndian.PutUint32(buf, uint32(n))
		r.mu.Lock()
		wire := r.wire
		r.mu.Unlock()
		if wire == nil {
			r.dropped.Add(1)
			continue
		}
		if _, err := wire.Write(buf[:4+n]); err != nil {
			r.dropped.Add(1)
			wire.Close() // the reader sees it and reconnects
			continue
		}
		r.toWire.Add(1)
	}
}

// connectLoop keeps a connection to socket_vmnet and passes its frames to
// the VM.
func (r *Relay) connectLoop(ctx context.Context, vm *net.UnixConn) {
	retry := r.Retry
	if retry == 0 {
		retry = 2 * time.Second
	}
	quiet := false
	for ctx.Err() == nil {
		conn, err := net.Dial("unix", r.VMNet)
		if err != nil {
			if !quiet {
				r.logf("relay: socket_vmnet: %v; retrying every %s", err, retry)
				quiet = true
			}
			select {
			case <-ctx.Done():
			case <-time.After(retry):
			}
			continue
		}
		quiet = false
		if uc, ok := conn.(*net.UnixConn); ok {
			_ = uc.SetReadBuffer(1 << 20)
			_ = uc.SetWriteBuffer(1 << 20)
		}
		r.logf("relay: connected to %s", r.VMNet)
		r.mu.Lock()
		r.wire = conn
		r.mu.Unlock()
		stop := context.AfterFunc(ctx, func() { conn.Close() })
		err = r.fromWire(conn, vm)
		stop()
		r.mu.Lock()
		r.wire = nil
		r.mu.Unlock()
		conn.Close()
		if ctx.Err() == nil {
			r.logf("relay: socket_vmnet: %v; reconnecting", err)
		}
	}
}

func (r *Relay) fromWire(conn net.Conn, vm *net.UnixConn) error {
	in := bufio.NewReaderSize(conn, 1<<20)
	frame := make([]byte, maxFrame)
	var head [4]byte
	for {
		if _, err := io.ReadFull(in, head[:]); err != nil {
			return err
		}
		n := binary.BigEndian.Uint32(head[:])
		if n > maxFrame {
			return fmt.Errorf("frame of %d bytes", n)
		}
		if _, err := io.ReadFull(in, frame[:n]); err != nil {
			return err
		}
		r.mu.Lock()
		peer := r.peer
		r.mu.Unlock()
		if peer == nil {
			r.dropped.Add(1)
			continue
		}
		if _, err := vm.WriteToUnix(frame[:n], peer); err != nil {
			r.dropped.Add(1)
			continue
		}
		r.toVM.Add(1)
	}
}

func (r *Relay) reportLoop(ctx context.Context) {
	every := r.Report
	if every == 0 {
		every = time.Minute
	}
	t := time.NewTicker(every)
	defer t.Stop()
	var last [3]uint64
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		now := [3]uint64{r.toWire.Load(), r.toVM.Load(), r.dropped.Load()}
		if now != last {
			r.logf("relay: %d frames to the wire, %d to the VM, %d dropped", now[0], now[1], now[2])
			last = now
		}
	}
}

// Counts returns the frames relayed each way and those dropped.
func (r *Relay) Counts() (toWire, toVM, dropped uint64) {
	return r.toWire.Load(), r.toVM.Load(), r.dropped.Load()
}

func writeStatus(path string, s Status) error {
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o644); err != nil {
		return fmt.Errorf("write relay status: %w", err)
	}
	return os.Rename(tmp, path)
}

// ReadStatus reads a relay's status file.
func ReadStatus(path string) (Status, error) {
	var s Status
	data, err := os.ReadFile(path)
	if err != nil {
		return s, err
	}
	return s, json.Unmarshal(data, &s)
}

// Paths of one adapter's files under dir.
func SocketPath(dir, adapter string) string { return filepath.Join(dir, adapter+".sock") }
func StatusPath(dir, adapter string) string { return filepath.Join(dir, adapter+".status") }
func LogPath(dir, adapter string) string    { return filepath.Join(dir, adapter+".log") }

// VMNetPath is socket_vmnet's socket for an adapter, as
// platform/macos/install-socket-vmnet.sh installs it.
func VMNetPath(adapter string) string { return "/var/run/socket_vmnet.bridged." + adapter }
