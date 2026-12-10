// fifochat: an ephemeral, end-to-end encrypted group chat for the terminal.
//
//	fifochat [-nick NAME]                       open the TUI
//	fifochat [-nick NAME] [-max N] host [PORT]  open the TUI, start a relay and join it
//	fifochat [-nick NAME] connect HOST[:PORT]
//	fifochat [-max N] serve [PORT]              headless relay only (no TUI)
package main

import (
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"syscall"

	tea "github.com/charmbracelet/bubbletea"
)

func main() {
	nick := flag.String("nick", defaultNick(), "your display name")
	maxPeople := flag.Int("max", defaultMax, "most people a relay you start lets into the room (2-64)")
	flag.Usage = func() {
		fmt.Fprint(os.Stderr, `usage:
  fifochat [-nick NAME]                       open the chat UI
  fifochat [-nick NAME] [-max N] host [PORT]  start a relay here and join it
  fifochat [-nick NAME] connect HOST[:PORT]   join someone's relay
  fifochat [-max N] serve [PORT]              run only a relay, without the UI

flags:
  -nick NAME   your display name (default: $FIFOCHAT_NICK or $USER)
  -max N       most people in a room on a relay you start, 2-64 (default 16)
`)
	}
	flag.Parse()
	args := flag.Args()
	if *maxPeople < 2 || *maxPeople > 64 {
		fmt.Fprintln(os.Stderr, "fifochat: -max must be between 2 and 64")
		os.Exit(2)
	}

	var start []string
	if len(args) > 0 {
		switch args[0] {
		case "serve":
			os.Exit(serveHeadless(args[1:], *maxPeople))
		case "host":
			start = append([]string{"/host"}, args[1:]...)
		case "connect", "join":
			if len(args) < 2 {
				flag.Usage()
				os.Exit(2)
			}
			start = append([]string{"/connect"}, args[1:]...)
		case "help", "-h", "--help":
			flag.Usage()
			return
		default:
			flag.Usage()
			os.Exit(2)
		}
	}

	n := cleanNick(*nick)
	if n == "" {
		n = "anon"
	}
	p := tea.NewProgram(newModel(n, *maxPeople, start), tea.WithAltScreen())
	if _, err := p.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "fifochat:", err)
		os.Exit(1)
	}
	fmt.Println("fifochat closed. Nothing was saved.")
}

func serveHeadless(args []string, maxPeople int) int {
	port := defaultPort
	if len(args) > 0 {
		p, err := strconv.Atoi(args[0])
		if err != nil || p < 1 || p > 65535 {
			fmt.Fprintln(os.Stderr, "fifochat: bad port", args[0])
			return 2
		}
		port = p
	}
	events := make(chan any, 256)
	r, err := StartRelay(port, maxPeople, func(e any) { events <- e })
	if err != nil {
		fmt.Fprintln(os.Stderr, "fifochat: could not listen:", shortErr(err))
		return 1
	}
	fmt.Printf("relay listening on port %d, room for %d people (ctrl+c to stop)\n", r.Port, r.Max)
	for _, ip := range localIPs() {
		fmt.Printf("  peers join with: fifochat connect %s:%d\n", ip, r.Port)
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	for {
		select {
		case <-sig:
			go r.Stop()
		case e := <-events:
			switch e := e.(type) {
			case relayEvent:
				fmt.Println("relay:", e.text)
			case relayStoppedEvent:
				fmt.Println("relay stopped; FIFOs deleted")
				return 0
			}
		}
	}
}
