// Package terminal provides interactive terminals and carries them over a
// single byte stream.
package terminal

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// Backend is a running terminal. Read returns its output.
type Backend interface {
	io.ReadWriter
	Resize(cols, rows int) error
	// Wait returns the exit code once the shell has ended, -1 if unknown.
	Wait() int
	// Close ends the shell if it is still running.
	Close() error
}

// Frames are a type byte, a big-endian uint32 length and the payload.
const (
	frameData   = 0 // both directions
	frameResize = 1 // to the shell: cols, rows as uint16
	frameExit   = 2 // from the shell: exit code as int32

	maxFrame = 64 << 10
)

func writeFrame(w io.Writer, typ byte, p []byte) error {
	b := make([]byte, 5+len(p))
	b[0] = typ
	binary.BigEndian.PutUint32(b[1:], uint32(len(p)))
	copy(b[5:], p)
	_, err := w.Write(b)
	return err
}

func readFrame(r io.Reader) (byte, []byte, error) {
	var h [5]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(h[1:])
	if n > maxFrame {
		return 0, nil, errors.New("terminal: frame too large")
	}
	p := make([]byte, n)
	_, err := io.ReadFull(r, p)
	return h[0], p, err
}

// Serve connects b to conn until the shell ends or conn is closed, and closes
// both.
func Serve(conn net.Conn, b Backend) {
	defer conn.Close()
	defer b.Close()

	go func() {
		defer b.Close() // the user is gone
		for {
			typ, p, err := readFrame(conn)
			if err != nil {
				return
			}
			switch {
			case typ == frameData:
				if _, err := b.Write(p); err != nil {
					return
				}
			case typ == frameResize && len(p) == 4:
				_ = b.Resize(int(binary.BigEndian.Uint16(p)), int(binary.BigEndian.Uint16(p[2:])))
			}
		}
	}()

	var reads atomic.Int64
	var idle atomic.Bool
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		buf := make([]byte, 32<<10)
		for {
			idle.Store(true)
			n, err := b.Read(buf)
			idle.Store(false)
			reads.Add(1)
			if n > 0 && writeFrame(conn, frameData, buf[:n]) != nil {
				b.Close()
				return
			}
			if err != nil {
				return
			}
		}
	}()

	code := b.Wait()
	// Deliver remaining output. A background job may keep the terminal open
	// forever, so stop once nothing has come for a moment.
	for last := int64(-1); ; {
		select {
		case <-drained:
		case <-time.After(200 * time.Millisecond):
			if n := reads.Load(); n != last || !idle.Load() {
				last = n
				continue
			}
		}
		break
	}
	_ = writeFrame(conn, frameExit, binary.BigEndian.AppendUint32(nil, uint32(int32(code))))
}

// Client is the user's end of a connection served by Serve.
type Client struct {
	conn net.Conn
	mu   sync.Mutex
}

func NewClient(conn net.Conn) *Client { return &Client{conn: conn} }

func (c *Client) frame(typ byte, p []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return writeFrame(c.conn, typ, p)
}

// Write sends input to the shell.
func (c *Client) Write(p []byte) (int, error) {
	for off := 0; off < len(p); off += maxFrame {
		if err := c.frame(frameData, p[off:min(off+maxFrame, len(p))]); err != nil {
			return off, err
		}
	}
	return len(p), nil
}

func (c *Client) Resize(cols, rows int) error {
	b := binary.BigEndian.AppendUint16(nil, uint16(cols))
	return c.frame(frameResize, binary.BigEndian.AppendUint16(b, uint16(rows)))
}

// Run copies output to w until the shell ends and returns its exit code.
func (c *Client) Run(w io.Writer) (int, error) {
	for {
		typ, p, err := readFrame(c.conn)
		if err != nil {
			return -1, err
		}
		switch {
		case typ == frameData:
			if _, err := w.Write(p); err != nil {
				return -1, err
			}
		case typ == frameExit && len(p) == 4:
			return int(int32(binary.BigEndian.Uint32(p))), nil
		}
	}
}
