package main

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// Relay is the "server". Each chat session is a pair of named pipes in a
// private temp directory:
//
//	<dir>/a  lines addressed to the client in slot a
//	<dir>/b  lines addressed to the client in slot b
//
// A TCP connection takes a free slot. Bytes it sends are written into the
// other slot's FIFO; bytes read from its own FIFO are sent back to it. The
// relay never holds a key, so it only ever forwards public keys and age
// ciphertext. When either client leaves, the other is told, both
// connections are closed and the FIFOs are deleted. The relay then waits for
// the next pair until it is stopped.
type Relay struct {
	Port int

	ln   net.Listener
	emit func(any)

	mu      sync.Mutex
	sess    *session
	stopped bool
	wg      sync.WaitGroup
}

type session struct {
	dir    string
	fifo   [2]*os.File // opened read-write so open() never blocks
	conns  [2]net.Conn
	ending bool
}

// Relay events delivered to the UI (or the headless logger).
type relayEvent struct {
	r       *Relay
	clients int
	text    string
	isErr   bool
}
type relayStoppedEvent struct{ r *Relay }

// plain wrappers stop io.Copy from trying splice/sendfile on the FIFOs, so
// every transfer goes through ordinary read/write calls.
type plainReader struct{ io.Reader }
type plainWriter struct{ io.Writer }

func StartRelay(port int, emit func(any)) (*Relay, error) {
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		return nil, err
	}
	r := &Relay{Port: ln.Addr().(*net.TCPAddr).Port, ln: ln, emit: emit}
	r.wg.Add(1)
	go r.acceptLoop()
	return r, nil
}

func (r *Relay) acceptLoop() {
	defer r.wg.Done()
	for {
		c, err := r.ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			time.Sleep(100 * time.Millisecond)
			continue
		}
		r.wg.Add(1)
		go func() { defer r.wg.Done(); r.handle(c) }()
	}
}

func newSession() (*session, error) {
	base := os.Getenv("XDG_RUNTIME_DIR")
	if st, err := os.Stat(base); base == "" || err != nil || !st.IsDir() {
		base = "/dev/shm"
		if st, err := os.Stat(base); err != nil || !st.IsDir() {
			base = os.TempDir()
		}
	}
	dir, err := os.MkdirTemp(base, "fifochat-relay.")
	if err != nil {
		return nil, err
	}
	s := &session{dir: dir}
	for i, name := range []string{"a", "b"} {
		p := filepath.Join(dir, name)
		if err := syscall.Mkfifo(p, 0o600); err != nil {
			s.teardown()
			return nil, fmt.Errorf("mkfifo: %w", err)
		}
		f, err := os.OpenFile(p, os.O_RDWR, 0)
		if err != nil {
			s.teardown()
			return nil, err
		}
		s.fifo[i] = f
	}
	return s, nil
}

func (s *session) count() int {
	n := 0
	for _, c := range s.conns {
		if c != nil {
			n++
		}
	}
	return n
}

func (s *session) teardown() {
	for _, c := range s.conns {
		if c != nil {
			c.Close()
		}
	}
	for _, f := range s.fifo {
		if f != nil {
			f.Close()
		}
	}
	os.RemoveAll(s.dir)
}

func (r *Relay) clients() int {
	if r.sess == nil {
		return 0
	}
	return r.sess.count()
}

func (r *Relay) handle(c net.Conn) {
	r.mu.Lock()
	if r.stopped {
		r.mu.Unlock()
		c.Close()
		return
	}
	if r.sess == nil {
		s, err := newSession()
		if err != nil {
			r.mu.Unlock()
			c.Close()
			r.emit(relayEvent{r: r, text: "could not create FIFOs: " + err.Error(), isErr: true})
			return
		}
		r.sess = s
	}
	s := r.sess
	slot := -1
	for i := range s.conns {
		if s.conns[i] == nil {
			slot = i
			break
		}
	}
	if slot < 0 || s.ending {
		r.mu.Unlock()
		c.SetWriteDeadline(time.Now().Add(2 * time.Second))
		io.WriteString(c, "SRV full\n")
		c.Close()
		r.emit(relayEvent{r: r, clients: 2, text: "turned away " + remoteHost(c) + " (session is full)"})
		return
	}
	s.conns[slot] = c
	n := s.count()
	r.mu.Unlock()
	r.emit(relayEvent{r: r, clients: n, text: fmt.Sprintf("%s joined slot %c (%d/2)", remoteHost(c), 'a'+slot, n)})

	go io.Copy(c, plainReader{s.fifo[slot]}) // my FIFO -> socket
	io.Copy(plainWriter{s.fifo[1-slot]}, c)  // socket -> peer's FIFO
	r.endSession(s, slot)
}

func (r *Relay) endSession(s *session, slot int) {
	r.mu.Lock()
	if s.ending {
		r.mu.Unlock()
		return
	}
	s.ending = true
	r.mu.Unlock()

	// Tell the other side, give it a moment to drain, then drop everything.
	s.fifo[1-slot].Write([]byte("\nSRV left\n"))
	time.Sleep(400 * time.Millisecond)
	s.teardown()

	r.mu.Lock()
	if r.sess == s {
		r.sess = nil
	}
	stopped := r.stopped
	r.mu.Unlock()
	if !stopped {
		r.emit(relayEvent{r: r, clients: 0, text: "session over, FIFOs wiped; waiting for the next pair"})
	}
}

// Stop closes the listener, ends any session and deletes its FIFOs.
func (r *Relay) Stop() {
	r.mu.Lock()
	if r.stopped {
		r.mu.Unlock()
		return
	}
	r.stopped = true
	s := r.sess
	r.sess = nil
	r.mu.Unlock()

	r.ln.Close()
	if s != nil {
		s.teardown()
	}
	done := make(chan struct{})
	go func() { r.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
	}
	r.emit(relayStoppedEvent{r: r})
}

func remoteHost(c net.Conn) string {
	h, _, err := net.SplitHostPort(c.RemoteAddr().String())
	if err != nil {
		return c.RemoteAddr().String()
	}
	return h
}
