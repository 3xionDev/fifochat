# fifochat

An ephemeral, end-to-end encrypted terminal chat for two people. It has a
full-screen TUI. The relay runs in the background of the same window, so you
can start and stop it without leaving the chat. Messages travel through named
pipes (FIFOs) behind a TCP port and are encrypted with [age](https://age-encryption.org).

```
 fifochat  ● encrypted with bob                                   relay on :7777
╭──────────────────────────────────────────────────╮╭────────────────────────────╮
│ · keys exchanged: end-to-end encryption is on    ││ RELAY                      │
│ · safety code 8033 e5ed af3c 2e42 5144: compare  ││ ● listening :7777          │
│ it with your peer by voice or in person          ││ clients 2/2                │
│ 02:53 alice hello bob                            ││                            │
│ 02:53 bob hi alice! safety codes match?          ││ SAFETY CODE                │
│                                                  ││ 8033 e5ed af3c 2e42 5144   │
╰──────────────────────────────────────────────────╯╰────────────────────────────╯
╭────────────────────────────────────────────────────────────────────────────────╮
│› type a message, or /help                                                      │
╰────────────────────────────────────────────────────────────────────────────────╯
```

## Build

You need Go 1.25 or later. The age library is built in, so no `age` binary is needed.

```bash
go build -o fifochat .
```

This works on Linux and macOS, which both have named pipes.

## Use

**Host:** open fifochat and press **ctrl+r**, or type `/host`. This starts the
relay in the background, joins it, and shows the IP your peer should use.

```bash
./fifochat -nick alice
```

**Peer:**

```bash
./fifochat -nick bob connect 192.168.1.20
```

Shortcuts: `fifochat host [port]` opens the TUI already hosting.
`fifochat serve [port]` runs only a relay, with no UI, for example on a
separate machine.

| Key / command       | What it does |
|---------------------|--------------|
| `ctrl+r`            | Toggle hosting: start the relay and join it, or stop the relay |
| `/host [port]`      | Start the relay (default port 7777) and join it |
| `/serve [port]`     | Start only the relay, in the background |
| `/stop`             | Stop the relay. This ends any chat on it and deletes its FIFOs |
| `/connect host[:p]` | Join a relay |
| `/leave`, `ctrl+x`  | Leave the current chat |
| `/nick name`        | Change your name. Your name is sent encrypted |
| `/fp`               | Show the safety code again |
| `/clear`, `/help`   | Clear the screen, or list the commands |
| `/quit`, `ctrl+c`   | Leave, stop the relay, and exit |
| `pgup`/`pgdn`, `↑`/`↓` | Scroll the chat, or recall lines you sent |

The relay keeps running between chats. When one pair finishes, the next pair
can connect, until you stop it.

## How it works

```
 client A ── TCP ──► relay slot a ──► FIFO "b" ──► relay slot b ── TCP ──► client B
          ◄─────────────────────────  FIFO "a" ◄──────────────────
```

- **Relay:** for each chat it creates a private temp directory (in RAM where
  possible) with two FIFOs, `a` and `b`. Each connection takes a slot.
  Whatever a client sends is written into the other slot's FIFO, and whatever
  is in a client's own FIFO is sent to it. A third person is told the chat is
  full. When either person leaves, the other is told, both connections close,
  and the FIFOs are deleted.
- **Handshake:** every chat starts with a new age X25519 keypair that exists
  only in memory.
  `HELLO fifochat/1 <pubkey>` ⇄ `HELLO fifochat/1 <pubkey>`, then `READY` ⇄ `READY`.
  You can only send a message after both sides hold both keys.
- **Messages:** each message and nickname is encrypted with age to the
  peer's key and sent as a base64 `MSG` or `NICK` line. The relay only
  ever sees public keys and ciphertext.
- **Ephemeral:** messages are kept only on screen and in memory. They are
  erased when the chat closes, along with the keys. Nothing is written to
  disk except the FIFOs, which hold no content once read and are deleted.
- Control and bidi-override characters in incoming text are stripped, so a
  peer cannot send terminal escape sequences or visually reorder text.

## Security notes

- The relay passes the public keys between the two clients, so a malicious
  relay could swap them (a man-in-the-middle attack). Both screens show a
  **safety code**, a hash of the two keys. Compare it by voice or in person.
  If the codes match, nobody is in the middle.
- The traffic is plain TCP. Anyone on the network can see when messages are
  sent and how big they are, but not what they say.

## Bash client

`contrib/fifochat.sh` is the original shell version. It needs `bash`, `age`,
and `socat`/`ncat` for its relay. It speaks the same protocol, so it can chat
with the TUI and use the TUI's relay, and the TUI can use its relay.
