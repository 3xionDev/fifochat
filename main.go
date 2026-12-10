// fifochat: an ephemeral, end-to-end encrypted two-person terminal chat.
//
//	fifochat [-nick NAME]                  open the TUI
//	fifochat [-nick NAME] host [port]      open the TUI, start a relay and join it
//	fifochat [-nick NAME] connect HOST[:PORT]
//	fifochat serve [port]                  headless relay only (no TUI)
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
	flag.Usage = func() {
		fmt.Fprint(os.Stderr, `usage:
  fifochat [-nick NAME]                       open the chat UI
  fifochat [-nick NAME] host [PORT]           start a relay here and join it
  fifochat [-nick NAME] connect HOST[:PORT]   join someone's relay
  fifochat serve [PORT]                       run only a relay, without the UI
`)
	}
	flag.Parse()
	args := flag.Args()

	var start []string
	if len(args) > 0 {
		switch args[0] {
		case "serve":
			os.Exit(serveHeadless(args[1:]))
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
	p := tea.NewProgram(newModel(n, start), tea.WithAltScreen())
	if _, err := p.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "fifochat:", err)
		os.Exit(1)
	}
	fmt.Println("fifochat closed. Nothing was saved.")
}

func serveHeadless(args []string) int {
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
	r, err := StartRelay(port, func(e any) { events <- e })
	if err != nil {
		fmt.Fprintln(os.Stderr, "fifochat: could not listen:", shortErr(err))
		return 1
	}
	fmt.Printf("relay listening on port %d (ctrl+c to stop)\n", r.Port)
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
