package main

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"filippo.io/age"
)

// Client is one chat session. Its age identity exists only in memory and is
// dropped when the session ends.
type Client struct {
	Addr string

	nick string
	id   *age.X25519Identity
	peer *age.X25519Recipient
	emit func(any)

	mu      sync.Mutex
	conn    net.Conn
	secure  bool
	closing bool
	done    bool
}

// Client events.
type clientStateEvent struct {
	c    *Client
	text string
}
type clientSecureEvent struct {
	c    *Client
	code string
}
type peerMsgEvent struct {
	c    *Client
	text string
	at   time.Time
}
type peerNickEvent struct {
	c    *Client
	nick string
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
	c := &Client{Addr: addr, nick: nick, id: id, emit: emit}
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
	c.id, c.peer = nil, nil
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
	conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, err := io.WriteString(conn, s+"\n")
	return err
}

func readFrame(r *bufio.Reader) (typ, body string, err error) {
	var line []byte
	for {
		chunk, isPrefix, err := r.ReadLine()
		if err != nil {
			return "", "", err
		}
		line = append(line, chunk...)
		if len(line) > maxLine {
			return "", "", errors.New("frame too long")
		}
		if !isPrefix {
			break
		}
	}
	s := strings.TrimRight(string(line), "\r")
	typ, body, _ = strings.Cut(s, " ")
	return typ, body, nil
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
	myKey := c.id.Recipient().String()
	c.mu.Unlock()

	c.emit(clientStateEvent{c: c, text: "connected to " + c.Addr + ", waiting for the other person"})
	if err := c.writeLine("HELLO " + protoVersion + " " + myKey); err != nil {
		c.finish("connection lost: "+shortErr(err), true)
		return
	}

	r := bufio.NewReaderSize(conn, 64<<10)

	// Handshake: swap public keys, then confirm with READY in both directions.
	var peerKey string
	gotReady := false
	for peerKey == "" || !gotReady {
		typ, body, err := readFrame(r)
		if err != nil {
			c.finish("connection closed during the handshake", true)
			return
		}
		switch typ {
		case "":
			continue
		case "HELLO":
			f := strings.Fields(body)
			switch {
			case len(f) != 2 || f[0] != protoVersion:
				c.finish("the other side speaks a different protocol", true)
				return
			case !pubKeyRe.MatchString(f[1]):
				c.finish("the other side sent an invalid public key", true)
				return
			case f[1] == myKey:
				c.finish("the other side echoed our own key; aborting", true)
				return
			case peerKey != "":
				c.finish("the other side sent a second key; aborting", true)
				return
			}
			rcpt, err := age.ParseX25519Recipient(f[1])
			if err != nil {
				c.finish("could not parse the other side's key", true)
				return
			}
			peerKey = f[1]
			c.mu.Lock()
			c.peer = rcpt
			c.mu.Unlock()
			c.emit(clientStateEvent{c: c, text: "received the other side's public key"})
			if err := c.writeLine("READY"); err != nil {
				c.finish("connection lost: "+shortErr(err), true)
				return
			}
		case "READY":
			if peerKey == "" {
				c.finish("READY arrived before a key; aborting", true)
				return
			}
			gotReady = true
		case "SRV":
			switch body {
			case "full":
				c.finish("that relay already has two people in it", true)
			default:
				c.finish("the other person left during the handshake", true)
			}
			return
		case "BYE":
			c.finish("the other person left during the handshake", true)
			return
		default:
			c.finish("unexpected "+sanitize(typ)+" during the handshake", true)
			return
		}
	}

	c.mu.Lock()
	c.secure = true
	c.mu.Unlock()
	c.emit(clientSecureEvent{c: c, code: safetyCode(myKey, peerKey)})
	c.sendFrame("NICK", c.nick)

	for {
		typ, body, err := readFrame(r)
		if err != nil {
			c.finish("connection closed", true)
			return
		}
		switch typ {
		case "MSG", "NICK":
			text, err := c.decrypt(body)
			if err != nil {
				c.emit(clientStateEvent{c: c, text: "! dropped a message that would not decrypt"})
				continue
			}
			if typ == "MSG" {
				c.emit(peerMsgEvent{c: c, text: sanitize(text), at: time.Now()})
			} else if n := cleanNick(text); n != "" {
				c.emit(peerNickEvent{c: c, nick: n})
			}
		case "BYE":
			c.finish("the other person left the chat", false)
			return
		case "SRV":
			if body == "left" {
				c.finish("the other person disconnected", false)
				return
			}
		}
	}
}

func (c *Client) encrypt(text string) (string, error) {
	c.mu.Lock()
	rcpt := c.peer
	c.mu.Unlock()
	if rcpt == nil {
		return "", errors.New("no peer key yet")
	}
	var buf bytes.Buffer
	w, err := age.Encrypt(&buf, rcpt)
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

func (c *Client) sendFrame(typ, text string) error {
	ct, err := c.encrypt(text)
	if err != nil {
		return err
	}
	return c.writeLine(typ + " " + ct)
}

// Send encrypts a message to the peer.
func (c *Client) Send(text string) error {
	c.mu.Lock()
	ok := c.secure && !c.done
	c.mu.Unlock()
	if !ok {
		return errors.New("not in an encrypted session yet")
	}
	return c.sendFrame("MSG", text)
}

func (c *Client) SetNick(n string) {
	c.mu.Lock()
	c.nick = n
	ok := c.secure && !c.done
	c.mu.Unlock()
	if ok {
		c.sendFrame("NICK", n)
	}
}

// Close says goodbye and hangs up. Safe to call more than once.
func (c *Client) Close() {
	c.mu.Lock()
	if c.closing || c.done {
		c.mu.Unlock()
		return
	}
	c.closing = true
	conn, secure := c.conn, c.secure
	c.mu.Unlock()
	if conn != nil {
		if secure {
			c.writeLine("BYE")
		}
		conn.Close()
	}
	if conn == nil {
		return // run() notices closing once the dial returns
	}
}

func shortErr(err error) string {
	var op *net.OpError
	if errors.As(err, &op) && op.Err != nil {
		return op.Err.Error()
	}
	return fmt.Sprint(err)
}
