package main

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"filippo.io/age"
)

// Client is one person's membership in a room. Its age identity is created
// when it connects, exists only in memory, and is dropped when it leaves.
//
// Keys are exchanged pairwise. A newcomer sends HELLO to everyone already in
// the room; each of them answers with its own HELLO and both sides confirm
// with READY. People already in the room never exchange keys again with
// each other because someone joined. A message is age-encrypted once, to
// the keys of everyone whose exchange has finished, and sent only to them.
type Client struct {
	Addr string

	nick  string
	id    *age.X25519Identity
	myKey string
	emit  func(any)

	mu      sync.Mutex
	conn    net.Conn
	myID    string
	peers   map[string]*peer
	joined  bool
	closing bool
	done    bool

	wmu sync.Mutex // serializes writes to conn
}

type peer struct {
	id        string
	key       string
	rcpt      *age.X25519Recipient
	sentHello bool
	sentReady bool
	gotReady  bool
	secure    bool
}

// Client events.
type clientStateEvent struct {
	c     *Client
	text  string
	isErr bool
}
type clientJoinedEvent struct {
	c      *Client
	myID   string
	others []string
}
type peerJoiningEvent struct {
	c  *Client
	id string
}
type peerSecureEvent struct {
	c    *Client
	id   string
	code string
}
type peerNickEvent struct {
	c    *Client
	id   string
	nick string
}
type peerMsgEvent struct {
	c    *Client
	id   string
	text string
	at   time.Time
}
type peerLeftEvent struct {
	c  *Client
	id string
}
type clientClosedEvent struct {
	c      *Client
	reason string
	isErr  bool
}

func Dial(addr, nick string, emit func(any)) (*Client, error) {
	id, err := age.GenerateX25519Identity()
	if err != nil {
		return nil, err
	}
	c := &Client{
		Addr:  addr,
		nick:  nick,
		id:    id,
		myKey: id.Recipient().String(),
		emit:  emit,
		peers: map[string]*peer{},
	}
	go c.run()
	return c, nil
}

func (c *Client) finish(reason string, isErr bool) {
	c.mu.Lock()
	if c.done {
		c.mu.Unlock()
		return
	}
	c.done = true
	if c.closing {
		reason, isErr = "you left the chat", false
	}
	if c.conn != nil {
		c.conn.Close()
	}
	c.id = nil
	c.peers = map[string]*peer{}
	c.mu.Unlock()
	c.emit(clientClosedEvent{c: c, reason: reason, isErr: isErr})
}

func (c *Client) writeLine(s string) error {
	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	if conn == nil {
		return errors.New("not connected")
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, err := io.WriteString(conn, s+"\n")
	return err
}

func (c *Client) warn(f string, a ...any) {
	c.emit(clientStateEvent{c: c, text: fmt.Sprintf(f, a...), isErr: true})
}

func (c *Client) run() {
	d := net.Dialer{Timeout: 8 * time.Second}
	conn, err := d.Dial("tcp", c.Addr)
	if err != nil {
		c.finish("could not reach "+c.Addr+": "+shortErr(err), true)
		return
	}
	c.mu.Lock()
	if c.closing {
		c.mu.Unlock()
		conn.Close()
		c.finish("", false)
		return
	}
	c.conn = conn
	c.mu.Unlock()

	br := bufio.NewReaderSize(conn, 64<<10)

	// The relay greets us with our id and the people already present.
	conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	line, err := readLine(br)
	if err != nil {
		c.finish("no answer from "+c.Addr+"; is it a fifochat 2 relay?", true)
		return
	}
	conn.SetReadDeadline(time.Time{})
	f := strings.Fields(line)
	switch {
	case len(f) == 2 && f[0] == "SRV" && f[1] == "full":
		c.finish("that room is full", true)
		return
	case len(f) < 3 || f[0] != "SRV" || f[1] != "welcome" || !idRe.MatchString(f[2]):
		c.finish(c.Addr+" is not a fifochat 2 relay", true)
		return
	}
	var others []string
	for _, id := range f[3:] {
		if idRe.MatchString(id) && id != f[2] {
			others = append(others, id)
		}
	}

	c.mu.Lock()
	c.myID = f[2]
	c.joined = true
	for _, id := range others {
		c.peers[id] = &peer{id: id, sentHello: true}
	}
	c.mu.Unlock()
	c.emit(clientJoinedEvent{c: c, myID: f[2], others: others})

	// We are the newcomer: start a key exchange with everyone present.
	for _, id := range others {
		if err := c.writeLine("TO " + id + " HELLO " + protoVersion + " " + c.myKey); err != nil {
			c.finish("connection lost: "+shortErr(err), true)
			return
		}
	}

	for {
		line, err := readLine(br)
		if err != nil {
			c.finish("connection closed", true)
			return
		}
		verb, rest, _ := strings.Cut(line, " ")
		switch verb {
		case "SRV":
			what, id, _ := strings.Cut(rest, " ")
			if !idRe.MatchString(id) || id == c.myID {
				continue
			}
			switch what {
			case "join":
				c.mu.Lock()
				if c.peers[id] == nil {
					c.peers[id] = &peer{id: id}
				}
				c.mu.Unlock()
				c.emit(peerJoiningEvent{c: c, id: id})
			case "left":
				c.mu.Lock()
				_, known := c.peers[id]
				delete(c.peers, id)
				c.mu.Unlock()
				if known {
					c.emit(peerLeftEvent{c: c, id: id})
				}
			}
		case "FROM":
			id, frame, _ := strings.Cut(rest, " ")
			if idRe.MatchString(id) && id != c.myID {
				if err := c.handleFrame(id, frame); err != nil {
					c.finish("connection lost: "+shortErr(err), true)
					return
				}
			}
		}
	}
}

func (c *Client) handleFrame(id, frame string) error {
	typ, body, _ := strings.Cut(frame, " ")

	c.mu.Lock()
	p := c.peers[id]
	if p == nil {
		// Frames only come from members the relay announced; tolerate a
		// missed announcement rather than drop the person.
		p = &peer{id: id}
		c.peers[id] = p
	}
	c.mu.Unlock()

	switch typ {
	case "HELLO":
		f := strings.Fields(body)
		switch {
		case len(f) != 2 || f[0] != protoVersion:
			c.warn("#%s speaks a different protocol; ignoring them", id)
			return nil
		case !pubKeyRe.MatchString(f[1]):
			c.warn("#%s sent an invalid public key; ignoring them", id)
			return nil
		case f[1] == c.myKey:
			c.warn("#%s sent back our own key; ignoring them", id)
			return nil
		}
		rcpt, err := age.ParseX25519Recipient(f[1])
		if err != nil {
			c.warn("#%s sent a key that does not parse; ignoring them", id)
			return nil
		}
		c.mu.Lock()
		if p.key != "" {
			changed := p.key != f[1]
			c.mu.Unlock()
			if changed {
				c.warn("#%s tried to swap its key mid-chat; kept the original", id)
			}
			return nil
		}
		for _, o := range c.peers {
			if o != p && o.key == f[1] {
				c.mu.Unlock()
				c.warn("#%s presented the key of #%s; ignoring them", id, o.id)
				return nil
			}
		}
		p.key, p.rcpt = f[1], rcpt
		sendHello := !p.sentHello
		p.sentHello, p.sentReady = true, true
		c.mu.Unlock()

		if sendHello { // they started the exchange: answer with our key
			if err := c.writeLine("TO " + id + " HELLO " + protoVersion + " " + c.myKey); err != nil {
				return err
			}
		}
		if err := c.writeLine("TO " + id + " READY"); err != nil {
			return err
		}
		return c.checkSecure(p)

	case "READY":
		c.mu.Lock()
		if p.key == "" {
			c.mu.Unlock()
			return nil // READY before a key means nothing
		}
		p.gotReady = true
		c.mu.Unlock()
		return c.checkSecure(p)

	case "MSG", "NICK":
		c.mu.Lock()
		ok := p.secure
		c.mu.Unlock()
		if !ok {
			return nil
		}
		text, err := c.decrypt(body)
		if err != nil {
			c.warn("dropped a message from #%s that would not decrypt", id)
			return nil
		}
		if typ == "MSG" {
			c.emit(peerMsgEvent{c: c, id: id, text: sanitize(text), at: time.Now()})
		} else if n := cleanNick(text); n != "" {
			c.emit(peerNickEvent{c: c, id: id, nick: n})
		}
	}
	return nil
}

// checkSecure finishes a pairwise exchange once both sides hold both keys.
func (c *Client) checkSecure(p *peer) error {
	c.mu.Lock()
	if p.secure || p.key == "" || !p.sentReady || !p.gotReady || c.peers[p.id] != p {
		c.mu.Unlock()
		return nil
	}
	p.secure = true
	rcpt, nick := p.rcpt, c.nick
	c.mu.Unlock()

	c.emit(peerSecureEvent{c: c, id: p.id, code: safetyCode(c.myKey, p.key)})
	ct, err := encryptTo([]age.Recipient{rcpt}, nick)
	if err != nil {
		return nil
	}
	return c.writeLine("TO " + p.id + " NICK " + ct)
}

func encryptTo(rcpts []age.Recipient, text string) (string, error) {
	var buf bytes.Buffer
	w, err := age.Encrypt(&buf, rcpts...)
	if err != nil {
		return "", err
	}
	if _, err := io.WriteString(w, text); err != nil {
		return "", err
	}
	if err := w.Close(); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes()), nil
}

func (c *Client) decrypt(b64 string) (string, error) {
	if !b64Re.MatchString(b64) {
		return "", errors.New("bad encoding")
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return "", err
	}
	c.mu.Lock()
	id := c.id
	c.mu.Unlock()
	if id == nil {
		return "", errors.New("closed")
	}
	r, err := age.Decrypt(bytes.NewReader(raw), id)
	if err != nil {
		return "", err
	}
	out, err := io.ReadAll(io.LimitReader(r, maxPlain))
	return string(out), err
}

// securePeers returns the ids (in order) and keys of everyone whose key
// exchange is complete, and how many are still mid-exchange.
func (c *Client) securePeers() (ids []string, rcpts []age.Recipient, pending int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var ps []*peer
	for _, p := range c.peers {
		if p.secure {
			ps = append(ps, p)
		} else {
			pending++
		}
	}
	sort.Slice(ps, func(i, j int) bool {
		a, _ := strconv.Atoi(ps[i].id)
		b, _ := strconv.Atoi(ps[j].id)
		return a < b
	})
	for _, p := range ps {
		ids = append(ids, p.id)
		rcpts = append(rcpts, p.rcpt)
	}
	return ids, rcpts, pending
}

var errNobody = errors.New("nobody to send to")

// Send encrypts a message once to everyone with a finished key exchange and
// sends it to them alone. It returns how many received it and how many were
// skipped because their exchange is still running.
func (c *Client) Send(kind, text string) (sent, pending int, err error) {
	c.mu.Lock()
	ok := c.joined && !c.done
	c.mu.Unlock()
	if !ok {
		return 0, 0, errors.New("not connected")
	}
	ids, rcpts, pending := c.securePeers()
	if len(ids) == 0 {
		return 0, pending, errNobody
	}
	ct, err := encryptTo(rcpts, text)
	if err != nil {
		return 0, pending, err
	}
	if err := c.writeLine("TO " + strings.Join(ids, ",") + " " + kind + " " + ct); err != nil {
		return 0, pending, err
	}
	return len(ids), pending, nil
}

func (c *Client) SetNick(n string) {
	c.mu.Lock()
	c.nick = n
	c.mu.Unlock()
	c.Send("NICK", n)
}

// Close says goodbye and hangs up. Safe to call more than once.
func (c *Client) Close() {
	c.mu.Lock()
	if c.closing || c.done {
		c.mu.Unlock()
		return
	}
	c.closing = true
	conn, joined := c.conn, c.joined
	c.mu.Unlock()
	if conn == nil {
		return // run() notices closing once the dial returns
	}
	if joined {
		c.writeLine("ALL BYE")
	}
	conn.Close()
}

func shortErr(err error) string {
	var op *net.OpError
	if errors.As(err, &op) && op.Err != nil {
		return op.Err.Error()
	}
	return fmt.Sprint(err)
}
