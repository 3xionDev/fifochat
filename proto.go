package main

import (
	"crypto/sha256"
	"encoding/hex"
	"net"
	"os"
	"regexp"
	"sort"
	"strings"
	"unicode"
)

// Wire protocol (one line per frame, shared with the bash client):
//
//	HELLO fifochat/1 <age X25519 public key>
//	READY
//	NICK <base64 age ciphertext>
//	MSG  <base64 age ciphertext>
//	BYE
//	SRV full | SRV left           (sent by the relay)
const (
	protoVersion = "fifochat/1"
	defaultPort  = 7777
	maxLine      = 1 << 20 // longest frame accepted from the network
	maxPlain     = 16 << 10
)

var (
	pubKeyRe = regexp.MustCompile(`^age1[02-9ac-hj-np-z]{58}$`)
	b64Re    = regexp.MustCompile(`^[A-Za-z0-9+/]+=*$`)
)

// sanitize removes control and bidi-override characters so a peer cannot
// inject terminal escape sequences or visually reorder text.
func sanitize(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\t':
			return ' '
		case unicode.IsControl(r):
			return -1
		case r >= 0x202A && r <= 0x202E, r >= 0x2066 && r <= 0x2069, r == 0x200E, r == 0x200F:
			return -1
		}
		return r
	}, s)
}

func cleanNick(s string) string {
	s = strings.Join(strings.Fields(sanitize(s)), "")
	if r := []rune(s); len(r) > 24 {
		s = string(r[:24])
	}
	return s
}

// safetyCode hashes both public keys in a fixed order. Both sides compute the
// same code; if a relay swapped keys, the codes differ.
func safetyCode(a, b string) string {
	keys := []string{a, b}
	sort.Strings(keys)
	sum := sha256.Sum256([]byte(keys[0] + keys[1]))
	h := hex.EncodeToString(sum[:])[:20]
	var parts []string
	for i := 0; i < len(h); i += 4 {
		parts = append(parts, h[i:i+4])
	}
	return strings.Join(parts, " ")
}

func defaultNick() string {
	for _, k := range []string{"FIFOCHAT_NICK", "USER", "USERNAME"} {
		if n := cleanNick(os.Getenv(k)); n != "" {
			return n
		}
	}
	return "anon"
}

func localIPs() []string {
	var out []string
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	for _, a := range addrs {
		ipn, ok := a.(*net.IPNet)
		if !ok || ipn.IP.IsLoopback() || ipn.IP.IsLinkLocalUnicast() {
			continue
		}
		if v4 := ipn.IP.To4(); v4 != nil {
			out = append(out, v4.String())
		}
	}
	return out
}
