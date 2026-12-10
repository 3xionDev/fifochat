package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Relay is the "server". The people connected to it form one room. The room
// is a private temp directory holding one named pipe (FIFO) per member:
//
//	<dir>/<id>   lines addressed to member <id>
//
// The relay reads each member's socket line by line. A line "TO <ids> <frame>"
// or "ALL <frame>" is rewritten as "FROM <sender> <frame>" and written into
// the FIFO of each addressee. Whatever is in a member's own FIFO is sent to
// its socket. The relay never holds a key, so it only ever forwards public
// keys and age ciphertext.
//
// A member's FIFO is deleted when they leave. When the last member leaves,
// the room directory is deleted too, and the next person to connect starts
// a fresh room. The relay keeps listening until it is stopped.
type Relay struct {
	Port int
	Max  int

	ln   net.Listener
	emit func(any)

	mu      sync.Mutex
	room    *room
	stopped bool
	wg      sync.WaitGroup
}

type room struct {
	dir     string
	next    int
	members map[string]*member
}

type member struct {
	id   string
	room *room
	conn net.Conn
	fifo *os.File // opened read-write so open() never blocks
	path string
	gone bool
}

// Relay events delivered to the UI (or the headless logger).
type relayEvent struct {
	r       *Relay
	clients int
	text    string
	isErr   bool
}
type relayStoppedEvent struct{ r *Relay }

// plainReader stops io.Copy from trying splice/sendfile on a FIFO, so every
// transfer goes through ordinary read/write calls.
type plainReader struct{ io.Reader }

func StartRelay(port, max int, emit func(any)) (*Relay, error) {
	if max < 2 {
		max = 2
	}
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		return nil, err
	}
	r := &Relay{Port: ln.Addr().(*net.TCPAddr).Port, Max: max, ln: ln, emit: emit}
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

func newRoomDir() (string, error) {
	base := os.Getenv("XDG_RUNTIME_DIR")
	if st, err := os.Stat(base); base == "" || err != nil || !st.IsDir() {
		base = "/dev/shm"
		if st, err := os.Stat(base); err != nil || !st.IsDir() {
			base = os.TempDir()
		}
	}
	return os.MkdirTemp(base, "fifochat-relay.")
}

// Clients returns how many people are in the room.
func (r *Relay) Clients() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.room == nil {
		return 0
	}
	return len(r.room.members)
}

// othersLocked lists the members other than skip, ordered by id.
func (rm *room) othersLocked(skip *member) []*member {
	var out []*member
	for _, m := range rm.members {
		if m != skip && !m.gone {
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, _ := strconv.Atoi(out[i].id)
		b, _ := strconv.Atoi(out[j].id)
		return a < b
	})
	return out
}

func (r *Relay) handle(c net.Conn) {
	r.mu.Lock()
	if r.stopped {
		r.mu.Unlock()
		c.Close()
		return
	}
	if r.room == nil {
		dir, err := newRoomDir()
		if err != nil {
			r.mu.Unlock()
			c.Close()
			r.emit(relayEvent{r: r, text: "could not create the room directory: " + err.Error(), isErr: true})
			return
		}
		r.room = &room{dir: dir, members: map[string]*member{}}
	}
	rm := r.room
	if len(rm.members) >= r.Max {
		n := len(rm.members)
		r.mu.Unlock()
		c.SetWriteDeadline(time.Now().Add(2 * time.Second))
		io.WriteString(c, "SRV full\n")
		c.Close()
		r.emit(relayEvent{r: r, clients: n, text: fmt.Sprintf("turned away %s (room is full, %d/%d)", remoteHost(c), n, r.Max)})
		return
	}
	rm.next++
	id := strconv.Itoa(rm.next)
	path := filepath.Join(rm.dir, id)
	var fifo *os.File
	err := syscall.Mkfifo(path, 0o600)
	if err == nil {
		fifo, err = os.OpenFile(path, os.O_RDWR, 0)
	}
	if err != nil {
		empty := len(rm.members) == 0
		if empty {
			r.room = nil
		}
		r.mu.Unlock()
		os.Remove(path)
		if empty {
			os.RemoveAll(rm.dir)
		}
		c.Close()
		r.emit(relayEvent{r: r, text: "could not create a FIFO: " + err.Error(), isErr: true})
		return
	}
	m := &member{id: id, room: rm, conn: c, fifo: fifo, path: path}
	others := rm.othersLocked(nil)
	rm.members[id] = m
	n := len(rm.members)
	r.mu.Unlock()

	// Existing members learn about the newcomer before any of its frames
	// can reach them. The newcomer learns who is present and starts a key
	// exchange with each of them; existing pairs are left alone.
	ids := make([]string, len(others))
	for i, o := range others {
		ids[i] = o.id
		r.deliver(o, "SRV join "+id)
	}
	r.deliver(m, strings.TrimSpace("SRV welcome "+id+" "+strings.Join(ids, " ")))
	r.emit(relayEvent{r: r, clients: n, text: fmt.Sprintf("#%s joined from %s (%d/%d in the room)", id, remoteHost(c), n, r.Max)})

	go io.Copy(c, plainReader{fifo}) // my FIFO -> my socket
	r.route(m)                       // my socket -> other members' FIFOs
	r.remove(m)
}

// deliver writes one line into a member's FIFO. A member whose FIFO stays
// full for 5 seconds is disconnected rather than allowed to stall the room.
// Writes to one FIFO never interleave: they share one *os.File, which
// serializes Write calls.
func (r *Relay) deliver(m *member, line string) {
	m.fifo.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if _, err := m.fifo.Write([]byte(line + "\n")); err != nil {
		m.conn.Close()
	}
}

func (r *Relay) route(m *member) {
	br := bufio.NewReaderSize(m.conn, 64<<10)
	for {
		line, err := readLine(br)
		if err != nil {
			return
		}
		verb, rest, _ := strings.Cut(line, " ")
		var targets []*member
		var frame string
		r.mu.Lock()
		switch verb {
		case "TO":
			var list string
			list, frame, _ = strings.Cut(rest, " ")
			seen := map[string]bool{}
			for _, id := range strings.Split(list, ",") {
				if t := m.room.members[id]; t != nil && t != m && !t.gone && !seen[id] {
					seen[id] = true
					targets = append(targets, t)
				}
			}
		case "ALL":
			frame = rest
			targets = m.room.othersLocked(m)
		}
		r.mu.Unlock()
		if verb != "TO" && verb != "ALL" && line != "" {
			r.deliver(m, "SRV unsupported")
			return // not a fifochat/2 client
		}
		if frame == "" {
			continue
		}
		out := "FROM " + m.id + " " + frame
		for _, t := range targets {
			r.deliver(t, out)
		}
	}
}

func (r *Relay) remove(m *member) {
	r.mu.Lock()
	if m.gone {
		r.mu.Unlock()
		return
	}
	m.gone = true
	rm := m.room
	if rm.members[m.id] == m {
		delete(rm.members, m.id)
	}
	others := rm.othersLocked(m)
	empty := len(rm.members) == 0
	if empty && r.room == rm {
		r.room = nil
	}
	stopped := r.stopped
	r.mu.Unlock()

	m.conn.Close()
	m.fifo.Close()
	os.Remove(m.path)
	for _, o := range others {
		r.deliver(o, "SRV left "+m.id)
	}
	if empty {
		os.RemoveAll(rm.dir)
	}
	if stopped {
		return
	}
	if empty {
		r.emit(relayEvent{r: r, clients: 0, text: fmt.Sprintf("#%s left; room empty, FIFOs wiped", m.id)})
	} else {
		r.emit(relayEvent{r: r, clients: len(others), text: fmt.Sprintf("#%s left; its FIFO is deleted (%d/%d in the room)", m.id, len(others), r.Max)})
	}
}

// Stop closes the listener, disconnects everyone and deletes the room.
func (r *Relay) Stop() {
	r.mu.Lock()
	if r.stopped {
		r.mu.Unlock()
		return
	}
	r.stopped = true
	rm := r.room
	r.room = nil
	var ms []*member
	if rm != nil {
		for _, m := range rm.members {
			m.gone = true
			ms = append(ms, m)
		}
	}
	r.mu.Unlock()

	r.ln.Close()
	for _, m := range ms {
		m.conn.Close()
		m.fifo.Close()
	}
	if rm != nil {
		os.RemoveAll(rm.dir)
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
