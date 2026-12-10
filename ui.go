package main

import (
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// ------------------------------------------------------------------ styles --

var (
	cAccent = lipgloss.AdaptiveColor{Light: "#5A4FCF", Dark: "#A79BFF"}
	cMe     = lipgloss.AdaptiveColor{Light: "#A15C00", Dark: "#F2B45A"}
	cOK     = lipgloss.AdaptiveColor{Light: "#1A7F37", Dark: "#5BD17A"}
	cWarn   = lipgloss.AdaptiveColor{Light: "#9A6700", Dark: "#E3B341"}
	cErr    = lipgloss.AdaptiveColor{Light: "#C62828", Dark: "#FF6B6B"}
	cDim    = lipgloss.AdaptiveColor{Light: "#6E6E6E", Dark: "#8A8A8A"}
	cBorder = lipgloss.AdaptiveColor{Light: "#BDBDBD", Dark: "#444444"}

	// One colour per person in the room, picked by their id.
	peerColors = []lipgloss.AdaptiveColor{
		{Light: "#00759E", Dark: "#5FD0F5"},
		{Light: "#A0267A", Dark: "#F28FD3"},
		{Light: "#2E7D32", Dark: "#8BDE8F"},
		{Light: "#6A3FB5", Dark: "#C3A6FF"},
		{Light: "#B23B00", Dark: "#FF9A6B"},
		{Light: "#00796B", Dark: "#5CE0CF"},
	}

	sTitle  = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#FFFFFF")).Background(cAccent).Padding(0, 1)
	sDim    = lipgloss.NewStyle().Foreground(cDim)
	sSys    = lipgloss.NewStyle().Foreground(cDim).Italic(true)
	sErr    = lipgloss.NewStyle().Foreground(cErr)
	sMe     = lipgloss.NewStyle().Foreground(cMe).Bold(true)
	sHead   = lipgloss.NewStyle().Foreground(cAccent).Bold(true)
	sOK     = lipgloss.NewStyle().Foreground(cOK)
	sWarn   = lipgloss.NewStyle().Foreground(cWarn)
	sBox    = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(cBorder)
	sBoxHot = sBox.BorderForeground(cAccent)
	sKey    = lipgloss.NewStyle().Foreground(cAccent).Bold(true)
)

func peerStyle(id string) lipgloss.Style {
	n, _ := strconv.Atoi(id)
	return lipgloss.NewStyle().Foreground(peerColors[n%len(peerColors)]).Bold(true)
}

const sideOuterW = 32

// ------------------------------------------------------------------- model --

type entryKind int

const (
	kSys entryKind = iota
	kErr
	kMe
	kPeer
)

type entry struct {
	at   time.Time
	kind entryKind
	who  string // display name at the time it was said
	pid  string // peer id, for its colour
	text string
}

type connState int

const (
	stOffline connState = iota
	stConnecting
	stJoined
)

type peerView struct {
	id     string
	nick   string
	code   string
	secure bool
}

type eventMsg struct{ ev any }

type model struct {
	w, h   int
	vp     viewport.Model
	in     textinput.Model
	ready  bool
	events chan any

	log     []entry
	history []string
	histPos int

	nick      string
	maxPeople int

	relay        *Relay
	relayClients int

	client   *Client
	state    connState
	myID     string
	peers    map[string]*peerView
	startCmd []string
}

func newModel(nick string, maxPeople int, startCmd []string) model {
	in := textinput.New()
	in.Prompt = "› "
	in.PromptStyle = sKey
	in.Placeholder = "type a message, or /help"
	in.CharLimit = 4000
	in.Focus()
	m := model{
		in:        in,
		vp:        viewport.New(0, 0),
		events:    make(chan any, 1024),
		nick:      nick,
		maxPeople: maxPeople,
		peers:     map[string]*peerView{},
		startCmd:  startCmd,
	}
	m.vp.KeyMap = viewport.KeyMap{} // the input owns the keyboard
	return m
}

// emitter is handed to the relay and client goroutines. It never blocks.
func (m *model) emitter() func(any) {
	ch := m.events
	return func(ev any) {
		select {
		case ch <- ev:
		default:
		}
	}
}

func waitEvent(ch chan any) tea.Cmd {
	return func() tea.Msg { return eventMsg{<-ch} }
}

type startMsg struct{}

func (m model) Init() tea.Cmd {
	return tea.Batch(textinput.Blink, waitEvent(m.events), func() tea.Msg { return startMsg{} })
}

// ---------------------------------------------------------------- helpers --

func (m *model) add(e entry) {
	if e.at.IsZero() {
		e.at = time.Now()
	}
	m.log = append(m.log, e)
	if len(m.log) > 2000 {
		m.log = m.log[len(m.log)-2000:]
	}
	m.refresh(true)
}
func (m *model) sys(f string, a ...any) { m.add(entry{kind: kSys, text: fmt.Sprintf(f, a...)}) }
func (m *model) err(f string, a ...any) { m.add(entry{kind: kErr, text: fmt.Sprintf(f, a...)}) }

func (m *model) render(e entry, width int) string {
	ts := sDim.Render(e.at.Format("15:04"))
	var s string
	switch e.kind {
	case kSys:
		s = sSys.Render("· " + e.text)
	case kErr:
		s = sErr.Render("! " + e.text)
	case kMe:
		s = ts + " " + sMe.Render(e.who) + " " + e.text
	case kPeer:
		s = ts + " " + peerStyle(e.pid).Render(e.who) + " " + e.text
	}
	return lipgloss.NewStyle().Width(width).Render(s)
}

func (m *model) refresh(follow bool) {
	if !m.ready {
		return
	}
	atBottom := m.vp.AtBottom()
	lines := make([]string, len(m.log))
	for i, e := range m.log {
		lines[i] = m.render(e, m.vp.Width)
	}
	m.vp.SetContent(strings.Join(lines, "\n"))
	if follow && atBottom || !follow {
		m.vp.GotoBottom()
	}
}

func (m *model) layout() {
	side := sideOuterW
	if m.w < 76 {
		side = 0
	}
	m.vp.Width = max(10, m.w-side-2-2) // border + 1 col padding each side
	m.vp.Height = max(3, m.h-1-3-1-2)  // header, input, footer, borders
	m.in.Width = max(10, m.w-4-lipgloss.Width(m.in.Prompt))
	m.ready = true
	m.refresh(false)
}

// name is how a person is shown: their nickname, or #id until it arrives.
// Two people with the same nickname are told apart by their ids.
func (m *model) name(id string) string {
	p := m.peers[id]
	if p == nil || p.nick == "" {
		return "#" + id
	}
	for oid, o := range m.peers {
		if oid != id && o.nick == p.nick {
			return p.nick + "#" + id
		}
	}
	if p.nick == m.nick {
		return p.nick + "#" + id
	}
	return p.nick
}

// peerIDs returns the ids of everyone else in the room, oldest first.
func (m *model) peerIDs() []string {
	ids := make([]string, 0, len(m.peers))
	for id := range m.peers {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		a, _ := strconv.Atoi(ids[i])
		b, _ := strconv.Atoi(ids[j])
		return a < b
	})
	return ids
}

func (m *model) counts() (secure, pending int) {
	for _, p := range m.peers {
		if p.secure {
			secure++
		} else {
			pending++
		}
	}
	return
}

func parsePort(s string) (int, error) {
	p, err := strconv.Atoi(s)
	if err != nil || p < 1 || p > 65535 {
		return 0, fmt.Errorf("bad port %q", s)
	}
	return p, nil
}

// --------------------------------------------------------------- actions --

func (m *model) startRelay(port int) bool {
	if m.relay != nil {
		m.sys("relay already running on port %d", m.relay.Port)
		return true
	}
	r, err := StartRelay(port, m.maxPeople, m.emitter())
	if err != nil {
		m.err("could not start relay on port %d: %s", port, shortErr(err))
		return false
	}
	m.relay, m.relayClients = r, 0
	m.sys("relay listening on port %d (room for %d people)", r.Port, r.Max)
	if ips := localIPs(); len(ips) > 0 {
		m.sys("others join with: /connect %s:%d", ips[0], r.Port)
	}
	return true
}

func (m *model) stopRelay() {
	if m.relay == nil {
		m.sys("the relay is not running")
		return
	}
	r := m.relay
	m.relay = nil
	m.relayClients = 0
	go r.Stop()
	m.sys("relay stopping; everyone on it is disconnected and its FIFOs are deleted")
}

func (m *model) resetChat() {
	m.client, m.state, m.myID = nil, stOffline, ""
	m.peers = map[string]*peerView{}
}

func (m *model) connect(addr string) {
	if m.client != nil {
		m.err("already in a chat; /leave first")
		return
	}
	c, err := Dial(addr, m.nick, m.emitter())
	if err != nil {
		m.err("could not create keys: %v", err)
		return
	}
	m.resetChat()
	m.client, m.state = c, stConnecting
	m.sys("generated a fresh age keypair for this chat")
	m.sys("dialing %s …", addr)
}

func (m *model) leave(quiet bool) {
	if m.client == nil {
		if !quiet {
			m.sys("not in a chat")
		}
		return
	}
	m.client.Close()
	m.resetChat()
	if !quiet {
		m.sys("you left the chat; your keys for it are gone")
		m.wipeChat()
	}
}

func (m *model) host(portArg string) {
	port := defaultPort
	if m.relay != nil {
		port = m.relay.Port
	}
	if portArg != "" {
		p, err := parsePort(portArg)
		if err != nil {
			m.err("%v", err)
			return
		}
		port = p
	}
	if !m.startRelay(port) {
		return
	}
	if m.client == nil {
		m.connect(net.JoinHostPort("127.0.0.1", strconv.Itoa(m.relay.Port)))
	}
}

func normalizeAddr(args []string) (string, error) {
	switch len(args) {
	case 1:
		a := args[0]
		if _, _, err := net.SplitHostPort(a); err == nil {
			return a, nil
		}
		return net.JoinHostPort(strings.Trim(a, "[]"), strconv.Itoa(defaultPort)), nil
	case 2:
		if _, err := parsePort(args[1]); err != nil {
			return "", err
		}
		return net.JoinHostPort(args[0], args[1]), nil
	}
	return "", fmt.Errorf("usage: /connect <host>[:port]")
}

// wipeChat erases the messages of a chat that has ended, keeping only the
// status lines, so nothing from a closed conversation stays on screen.
func (m *model) wipeChat() {
	kept := m.log[:0]
	n := 0
	for _, e := range m.log {
		if e.kind == kMe || e.kind == kPeer {
			n++
			continue
		}
		kept = append(kept, e)
	}
	for i := len(kept); i < len(m.log); i++ {
		m.log[i] = entry{}
	}
	m.log = kept
	if n > 0 {
		m.sys("erased %d message(s) from the closed chat", n)
	} else {
		m.refresh(false)
	}
}

func (m *model) help() {
	for _, l := range []string{
		"/host [port]        start a relay here and join it (ctrl+r toggles)",
		"/serve [port]       start only the relay, in the background",
		"/stop               stop the relay (disconnects everyone, deletes FIFOs)",
		"/connect host[:p]   join someone else's relay",
		"/leave              leave the current chat (ctrl+x)",
		"/who                list the people in the room",
		"/fp                 show each person's safety code",
		"/nick name          change your name (sent encrypted)",
		"/clear              clear the screen",
		"/quit               leave, stop the relay, exit (ctrl+c)",
		"pgup/pgdn scroll, up/down recall sent lines",
	} {
		m.sys("%s", l)
	}
}

func (m *model) who() {
	if m.client == nil {
		m.sys("not in a chat")
		return
	}
	secure, pending := m.counts()
	m.sys("in the room: you (%s, #%s) and %d other(s)", m.nick, m.myID, secure+pending)
	for _, id := range m.peerIDs() {
		p := m.peers[id]
		if p.secure {
			m.sys("  %s: encrypted, safety code %s", m.name(id), p.code)
		} else {
			m.sys("  %s: still exchanging keys", m.name(id))
		}
	}
}

func (m *model) command(line string) tea.Cmd {
	f := strings.Fields(line)
	cmd, args := strings.ToLower(f[0]), f[1:]
	arg0 := ""
	if len(args) > 0 {
		arg0 = args[0]
	}
	switch cmd {
	case "/help", "/h", "/?":
		m.help()
	case "/host":
		m.host(arg0)
	case "/serve", "/server", "/start":
		port := defaultPort
		if arg0 != "" {
			p, err := parsePort(arg0)
			if err != nil {
				m.err("%v", err)
				return nil
			}
			port = p
		}
		m.startRelay(port)
	case "/stop":
		m.stopRelay()
	case "/connect", "/join", "/c":
		addr, err := normalizeAddr(args)
		if err != nil {
			m.err("%v", err)
			return nil
		}
		m.connect(addr)
	case "/leave", "/part", "/disconnect":
		m.leave(false)
	case "/who", "/people", "/names":
		m.who()
	case "/nick":
		n := cleanNick(strings.Join(args, ""))
		if n == "" {
			m.err("usage: /nick <name>")
			return nil
		}
		m.nick = n
		if m.client != nil {
			m.client.SetNick(n)
		}
		m.sys("you are now %s", n)
	case "/fp", "/code", "/codes", "/safety":
		any := false
		for _, id := range m.peerIDs() {
			if p := m.peers[id]; p.secure {
				m.sys("safety code with %s: %s", m.name(id), p.code)
				any = true
			}
		}
		if !any {
			m.sys("no safety codes yet; one appears for each person once you have exchanged keys")
		} else {
			m.sys("each code must match the one that person sees for you; compare them out-of-band")
		}
	case "/clear":
		m.log = nil
		m.refresh(false)
	case "/quit", "/exit", "/q":
		return m.quit()
	default:
		m.err("unknown command %s (try /help)", cmd)
	}
	return nil
}

func (m *model) quit() tea.Cmd {
	m.leave(true)
	if m.relay != nil {
		r := m.relay
		m.relay = nil
		r.Stop()
	}
	return tea.Quit
}

// ----------------------------------------------------------------- update --

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.w, m.h = msg.Width, msg.Height
		m.layout()
		return m, nil

	case startMsg:
		m.sys("fifochat: end-to-end encrypted group chat, nothing is saved. You are %s.", m.nick)
		if len(m.startCmd) > 0 {
			return m, m.command(strings.Join(m.startCmd, " "))
		}
		m.sys("/host to start a chat here, /connect <ip> to join one, /help for more")
		return m, nil

	case eventMsg:
		m.handleEvent(msg.ev)
		return m, waitEvent(m.events)

	case tea.KeyMsg:
		switch msg.String() {
		case "ctrl+c":
			return m, m.quit()
		case "ctrl+r":
			if m.relay != nil {
				m.stopRelay()
			} else {
				m.host("")
			}
			return m, nil
		case "ctrl+x":
			m.leave(false)
			return m, nil
		case "pgup":
			m.vp.HalfPageUp()
			return m, nil
		case "pgdown":
			m.vp.HalfPageDown()
			return m, nil
		case "up":
			if len(m.history) > 0 && m.histPos > 0 {
				m.histPos--
				m.in.SetValue(m.history[m.histPos])
				m.in.CursorEnd()
			}
			return m, nil
		case "down":
			if m.histPos < len(m.history)-1 {
				m.histPos++
				m.in.SetValue(m.history[m.histPos])
				m.in.CursorEnd()
			} else {
				m.histPos = len(m.history)
				m.in.SetValue("")
			}
			return m, nil
		case "enter":
			line := strings.TrimSpace(m.in.Value())
			m.in.SetValue("")
			if line == "" {
				return m, nil
			}
			m.history = append(m.history, line)
			m.histPos = len(m.history)
			if strings.HasPrefix(line, "/") {
				return m, m.command(line)
			}
			m.say(line)
			return m, nil
		}
	}
	var cmd tea.Cmd
	m.in, cmd = m.in.Update(msg)
	return m, cmd
}

func (m *model) say(line string) {
	if m.client == nil {
		m.err("not in a chat. /host to start one or /connect <ip> to join one")
		return
	}
	if m.state != stJoined {
		m.err("still connecting; nothing was sent")
		return
	}
	sent, pending, err := m.client.Send("MSG", line)
	switch {
	case err == errNobody && pending > 0:
		m.err("still exchanging keys with everyone here; nothing was sent")
		return
	case err == errNobody:
		m.err("nobody else is here yet; nothing was sent")
		return
	case err != nil:
		m.err("not sent: %v", err)
		return
	}
	m.add(entry{kind: kMe, who: m.nick, text: sanitize(line)})
	if pending > 0 {
		m.sys("sent to %d; %d still exchanging keys did not get it", sent, pending)
	}
}

func (m *model) handleEvent(ev any) {
	switch e := ev.(type) {
	case relayEvent:
		if e.r != m.relay {
			return
		}
		m.relayClients = e.clients
		if e.isErr {
			m.err("relay: %s", e.text)
		} else {
			m.sys("relay: %s", e.text)
		}
	case relayStoppedEvent:
		m.sys("relay stopped on port %d", e.r.Port)

	case clientStateEvent:
		if e.c != m.client {
			return
		}
		if e.isErr {
			m.err("%s", e.text)
		} else {
			m.sys("%s", e.text)
		}
	case clientJoinedEvent:
		if e.c != m.client {
			return
		}
		m.state, m.myID = stJoined, e.myID
		for _, id := range e.others {
			m.peers[id] = &peerView{id: id}
		}
		if len(e.others) == 0 {
			m.sys("joined %s as #%s. You're the first one here.", e.c.Addr, e.myID)
		} else {
			m.sys("joined %s as #%s with %d other(s); exchanging keys with each of them", e.c.Addr, e.myID, len(e.others))
		}
	case peerJoiningEvent:
		if e.c != m.client {
			return
		}
		if m.peers[e.id] == nil {
			m.peers[e.id] = &peerView{id: e.id}
		}
		m.sys("#%s is joining; exchanging keys with them", e.id)
	case peerSecureEvent:
		if e.c != m.client {
			return
		}
		p := m.peers[e.id]
		if p == nil {
			p = &peerView{id: e.id}
			m.peers[e.id] = p
		}
		p.secure, p.code = true, e.code
		m.sys("encrypted channel with #%s is up; safety code %s", e.id, e.code)
	case peerNickEvent:
		if e.c != m.client {
			return
		}
		p := m.peers[e.id]
		if p == nil {
			return
		}
		before := m.name(e.id)
		p.nick = e.nick
		if after := m.name(e.id); after != before {
			m.sys("%s is now %s", before, after)
		}
	case peerMsgEvent:
		if e.c != m.client {
			return
		}
		m.add(entry{at: e.at, kind: kPeer, who: m.name(e.id), pid: e.id, text: e.text})
	case peerLeftEvent:
		if e.c != m.client {
			return
		}
		name := m.name(e.id)
		delete(m.peers, e.id)
		m.sys("%s left; their key is dropped", name)
	case clientClosedEvent:
		if e.c != m.client {
			return
		}
		m.resetChat()
		if e.isErr {
			m.err("%s", e.reason)
		} else {
			m.sys("%s", e.reason)
		}
		m.sys("chat closed; your keys for it are gone")
		m.wipeChat()
	}
}

// ------------------------------------------------------------------- view --

func (m model) statusBadge() string {
	switch m.state {
	case stJoined:
		secure, pending := m.counts()
		switch {
		case secure > 0 && pending > 0:
			return sOK.Render(fmt.Sprintf("● encrypted · %d", secure)) + sWarn.Render(fmt.Sprintf(" ◌ %d joining", pending))
		case secure > 0:
			return sOK.Render("● encrypted")
		case pending > 0:
			return sWarn.Render("◌ key exchange")
		}
		return sWarn.Render("◌ waiting for others")
	case stConnecting:
		return sWarn.Render("◌ connecting")
	}
	return sDim.Render("○ offline")
}

func (m model) sidebar(innerW, innerH int) string {
	var b []string
	row := func(s string) { b = append(b, s) }
	kv := func(k, v string) { row(sDim.Render(k) + " " + v) }

	row(sHead.Render("RELAY"))
	if m.relay != nil {
		row(sOK.Render("● listening") + sDim.Render(fmt.Sprintf(" :%d", m.relay.Port)))
		kv("people", fmt.Sprintf("%d/%d", m.relayClients, m.relay.Max))
		ips := localIPs()
		if len(ips) == 0 {
			ips = []string{"127.0.0.1"}
		}
		for i, ip := range ips {
			if i == 2 {
				break
			}
			row(sDim.Render("  ") + ip)
		}
	} else {
		row(sDim.Render("○ stopped"))
	}
	row("")
	row(sHead.Render("CHAT"))
	row(m.statusBadge())
	if m.client != nil {
		kv("to", m.client.Addr)
	}
	me := sMe.Render(m.nick)
	if m.myID != "" {
		me += sDim.Render(" #" + m.myID)
	}
	kv("you", me)

	if len(m.peers) > 0 {
		row("")
		row(sHead.Render(fmt.Sprintf("PEOPLE (%d)", len(m.peers))))
		for _, id := range m.peerIDs() {
			p := m.peers[id]
			if p.secure {
				row(sOK.Render("● ") + peerStyle(id).Render(m.name(id)))
				row(sDim.Render("  " + p.code))
			} else {
				row(sWarn.Render("◌ ") + sDim.Render(m.name(id)+" joining…"))
			}
		}
		row(sDim.Render("each code must match theirs"))
	}
	row("")
	row(sHead.Render("KEYS"))
	for _, k := range [][2]string{{"ctrl+r", "host / stop"}, {"ctrl+x", "leave chat"}, {"ctrl+c", "quit"}, {"/help", "commands"}} {
		row(sKey.Render(fmt.Sprintf("%-7s", k[0])) + sDim.Render(k[1]))
	}
	if len(b) > innerH {
		b = b[:innerH]
	}
	return lipgloss.NewStyle().Width(innerW).Height(innerH).Padding(0, 1).Render(strings.Join(b, "\n"))
}

func (m model) View() string {
	if !m.ready {
		return "starting…"
	}
	// Header
	left := sTitle.Render("fifochat") + " " + m.statusBadge()
	if secure, _ := m.counts(); secure > 0 {
		var names []string
		for _, id := range m.peerIDs() {
			if m.peers[id].secure {
				names = append(names, m.name(id))
			}
		}
		with := strings.Join(names, ", ")
		if len(names) > 3 {
			with = strings.Join(names[:3], ", ") + fmt.Sprintf(" +%d", len(names)-3)
		}
		left += sDim.Render(" with ") + with
	}
	right := sDim.Render("relay ") + sDim.Render("off")
	if m.relay != nil {
		right = sDim.Render("relay ") + sOK.Render(fmt.Sprintf("on :%d", m.relay.Port))
	}
	if lipgloss.Width(left)+lipgloss.Width(right)+1 > m.w {
		left = lipgloss.NewStyle().MaxWidth(max(1, m.w-lipgloss.Width(right)-1)).Render(left)
	}
	gap := max(1, m.w-lipgloss.Width(left)-lipgloss.Width(right))
	header := left + strings.Repeat(" ", gap) + right

	// Body
	chat := sBox.Width(m.vp.Width+2).Height(m.vp.Height).Padding(0, 1).Render(m.vp.View())
	body := chat
	if m.w >= 76 {
		side := sBox.Render(m.sidebar(sideOuterW-2-2, m.vp.Height))
		body = lipgloss.JoinHorizontal(lipgloss.Top, chat, side)
	}

	inBox := sBoxHot.Width(m.w - 2).Render(m.in.View())

	scroll := ""
	if !m.vp.AtBottom() {
		scroll = sWarn.Render(" ↓ more below (pgdn)")
	}
	footer := sDim.Render(" messages live only in memory and are erased when the chat closes") + scroll

	return lipgloss.JoinVertical(lipgloss.Left, header, body, inBox, footer)
}
