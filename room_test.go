package main

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"
	"time"
)

// --- helpers ---------------------------------------------------------------

type tclient struct {
	t  *testing.T
	c  *Client
	ev chan any
}

func startRelay(t *testing.T, max int) *Relay {
	t.Helper()
	r, err := StartRelay(0, max, func(any) {})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Stop)
	return r
}

func join(t *testing.T, r *Relay, nick string) *tclient {
	t.Helper()
	ev := make(chan any, 256)
	c, err := Dial(fmt.Sprintf("127.0.0.1:%d", r.Port), nick, func(e any) { ev <- e })
	if err != nil {
		t.Fatal(err)
	}
	tc := &tclient{t: t, c: c, ev: ev}
	t.Cleanup(c.Close)
	tc.wait("join", func(e any) bool { _, ok := e.(clientJoinedEvent); return ok })
	return tc
}

// wait consumes events until pred matches one, failing after 5 seconds.
// Everything consumed on the way is returned, the match last.
func (tc *tclient) wait(what string, pred func(any) bool) []any {
	tc.t.Helper()
	var seen []any
	deadline := time.After(5 * time.Second)
	for {
		select {
		case e := <-tc.ev:
			seen = append(seen, e)
			if pred(e) {
				return seen
			}
			if cl, ok := e.(clientClosedEvent); ok {
				tc.t.Fatalf("%s: closed while waiting for %s: %s", tc.c.nick, what, cl.reason)
			}
		case <-deadline:
			tc.t.Fatalf("%s: timed out waiting for %s (saw %#v)", tc.c.nick, what, seen)
		}
	}
}

// drain returns whatever events arrive within d.
func (tc *tclient) drain(d time.Duration) []any {
	var seen []any
	end := time.After(d)
	for {
		select {
		case e := <-tc.ev:
			seen = append(seen, e)
		case <-end:
			return seen
		}
	}
}

func (tc *tclient) secureWith(id string) string {
	tc.t.Helper()
	return tc.secureWithAll(id)[id]
}

// secureWithAll waits until the key exchange with every id has finished, in
// whatever order they finish, and returns the safety code for each.
func (tc *tclient) secureWithAll(ids ...string) map[string]string {
	tc.t.Helper()
	codes := map[string]string{}
	want := map[string]bool{}
	for _, id := range ids {
		want[id] = true
	}
	tc.wait(fmt.Sprintf("secure with %v", ids), func(e any) bool {
		if s, ok := e.(peerSecureEvent); ok && want[s.id] {
			codes[s.id] = s.code
		}
		return len(codes) == len(want)
	})
	return codes
}

func (tc *tclient) gotMsg(from, text string) {
	tc.t.Helper()
	tc.wait(fmt.Sprintf("%q from #%s", text, from), func(e any) bool {
		m, ok := e.(peerMsgEvent)
		return ok && m.id == from && m.text == text
	})
}

func (tc *tclient) id() string {
	tc.c.mu.Lock()
	defer tc.c.mu.Unlock()
	return tc.c.myID
}

func (tc *tclient) peerKey(id string) string {
	tc.c.mu.Lock()
	defer tc.c.mu.Unlock()
	if p := tc.c.peers[id]; p != nil {
		return p.key
	}
	return ""
}

// spy is a raw TCP member that never answers, so it records exactly which
// lines the relay hands to someone already in the room.
type spy struct {
	conn  net.Conn
	lines chan string
}

func joinSpy(t *testing.T, r *Relay) *spy {
	t.Helper()
	conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", r.Port))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	s := &spy{conn: conn, lines: make(chan string, 256)}
	go func() {
		br := bufio.NewReader(conn)
		for {
			l, err := readLine(br)
			if err != nil {
				close(s.lines)
				return
			}
			s.lines <- l
		}
	}()
	return s
}

func (s *spy) collect(d time.Duration) []string {
	var out []string
	end := time.After(d)
	for {
		select {
		case l, ok := <-s.lines:
			if !ok {
				return out
			}
			out = append(out, l)
		case <-end:
			return out
		}
	}
}

// --- tests -----------------------------------------------------------------

func TestNewcomerHandshakesWithEveryoneAndExistingPairsAreUntouched(t *testing.T) {
	r := startRelay(t, 8)
	a := join(t, r, "alice")
	b := join(t, r, "bob")
	abCode := a.secureWith(b.id())
	if got := b.secureWith(a.id()); got != abCode {
		t.Fatalf("alice and bob see different safety codes: %s vs %s", abCode, got)
	}
	aKeyAtB, bKeyAtA := b.peerKey(a.id()), a.peerKey(b.id())

	c := join(t, r, "carol")
	codes := c.secureWithAll(a.id(), b.id())
	acCode, bcCode := codes[a.id()], codes[b.id()]

	// Existing members only see a key exchange with the newcomer.
	for _, tc := range []*tclient{a, b} {
		seen := tc.wait("secure with carol", func(e any) bool {
			s, ok := e.(peerSecureEvent)
			return ok && s.id == c.id()
		})
		seen = append(seen, tc.drain(300*time.Millisecond)...)
		for _, e := range seen {
			if s, ok := e.(peerSecureEvent); ok && s.id != c.id() {
				t.Fatalf("%s renegotiated with #%s when carol joined", tc.c.nick, s.id)
			}
		}
	}
	if b.peerKey(a.id()) != aKeyAtB || a.peerKey(b.id()) != bKeyAtA {
		t.Fatal("alice/bob keys changed when carol joined")
	}
	if acCode == bcCode || acCode == abCode {
		t.Fatal("safety codes should differ per pair")
	}

	// One message reaches everyone.
	if n, pending, err := a.c.Send("MSG", "hello everyone"); err != nil || n != 2 || pending != 0 {
		t.Fatalf("send: n=%d pending=%d err=%v", n, pending, err)
	}
	b.gotMsg(a.id(), "hello everyone")
	c.gotMsg(a.id(), "hello everyone")
	if _, _, err := c.c.Send("MSG", "hi from carol"); err != nil {
		t.Fatal(err)
	}
	a.gotMsg(c.id(), "hi from carol")
	b.gotMsg(c.id(), "hi from carol")
}

func TestOnlyTheNewcomerSendsHello(t *testing.T) {
	r := startRelay(t, 8)
	s := joinSpy(t, r)
	if got := s.collect(300 * time.Millisecond); len(got) != 1 || got[0] != "SRV welcome 1" {
		t.Fatalf("spy greeting = %q", got)
	}

	b := join(t, r, "bob")
	c := join(t, r, "carol")
	c.secureWithAll(b.id())
	b.secureWithAll(c.id())

	// The spy (an existing member) gets one join and one HELLO per newcomer,
	// and nothing else: bob does not send it anything again when carol joins.
	got := s.collect(500 * time.Millisecond)
	var hellos []string
	for _, l := range got {
		if strings.Contains(l, " HELLO ") {
			hellos = append(hellos, strings.Fields(l)[1])
		}
	}
	if fmt.Sprint(hellos) != "[2 3]" {
		t.Fatalf("spy received HELLOs from %v, want one each from #2 and #3; lines: %q", hellos, got)
	}
	for _, l := range got {
		if strings.Contains(l, " MSG ") || strings.Contains(l, " NICK ") {
			t.Fatalf("spy never finished a key exchange but received %q", l)
		}
	}

	// Messages go only to people with a finished exchange: never the spy.
	if _, pending, err := b.c.Send("MSG", "not for the spy"); err != nil || pending != 1 {
		t.Fatalf("send: pending=%d err=%v", pending, err)
	}
	c.gotMsg(b.id(), "not for the spy")
	for _, l := range s.collect(300 * time.Millisecond) {
		if strings.Contains(l, " MSG ") {
			t.Fatalf("spy received a message: %q", l)
		}
	}
}

func TestLeavingDropsOnlyThatPersonAndTheirFIFO(t *testing.T) {
	r := startRelay(t, 8)
	a := join(t, r, "alice")
	b := join(t, r, "bob")
	c := join(t, r, "carol")
	a.secureWithAll(b.id(), c.id())
	b.secureWithAll(a.id(), c.id())

	r.mu.Lock()
	dir := r.room.dir
	r.mu.Unlock()
	if n := countFiles(t, dir); n != 3 {
		t.Fatalf("expected 3 FIFOs, found %d", n)
	}

	cid := c.id()
	c.c.Close()
	for _, tc := range []*tclient{a, b} {
		tc.wait("carol leaving", func(e any) bool {
			l, ok := e.(peerLeftEvent)
			return ok && l.id == cid
		})
	}
	time.Sleep(100 * time.Millisecond)
	if n := countFiles(t, dir); n != 2 {
		t.Fatalf("expected 2 FIFOs after carol left, found %d", n)
	}

	if n, _, err := a.c.Send("MSG", "still here"); err != nil || n != 1 {
		t.Fatalf("send after leave: n=%d err=%v", n, err)
	}
	b.gotMsg(a.id(), "still here")

	a.c.Close()
	b.c.Close()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(dir); os.IsNotExist(err) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("room directory still exists after everyone left")
}

func TestRoomLimit(t *testing.T) {
	r := startRelay(t, 2)
	join(t, r, "alice")
	join(t, r, "bob")
	ev := make(chan any, 16)
	c, err := Dial(fmt.Sprintf("127.0.0.1:%d", r.Port), "carol", func(e any) { ev <- e })
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	select {
	case e := <-ev:
		cl, ok := e.(clientClosedEvent)
		if !ok || !strings.Contains(cl.reason, "full") {
			t.Fatalf("expected a full-room refusal, got %#v", e)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no refusal")
	}
}

func TestStopDisconnectsEveryoneAndWipesTheRoom(t *testing.T) {
	r, err := StartRelay(0, 8, func(any) {})
	if err != nil {
		t.Fatal(err)
	}
	a := join(t, r, "alice")
	b := join(t, r, "bob")
	a.secureWith(b.id())
	r.mu.Lock()
	dir := r.room.dir
	r.mu.Unlock()
	r.Stop()
	for _, tc := range []*tclient{a, b} {
		tc.wait("disconnect", func(e any) bool { _, ok := e.(clientClosedEvent); return ok })
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("room directory survived Stop")
	}
}

func countFiles(t *testing.T, dir string) int {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	return len(es)
}
