# fifochat

An ephemeral, end-to-end encrypted group chat for the terminal. It has a
full-screen TUI. The relay runs in the background of the same window, so you
can start and stop it without leaving the chat. Messages travel through named
pipes (FIFOs) behind a TCP port and are encrypted with [age](https://age-encryption.org).

```
 fifochat  ● encrypted with bob, carol                              relay on :7795
╭──────────────────────────────────────────────────────╮╭────────────────────────────╮
│ · #3 is joining; exchanging keys with them           ││ PEOPLE (2)                 │
│ · encrypted channel with #3 is up; safety code a8a8… ││ ● bob                      │
│ · #3 is now carol                                    ││   f2de b2cd 05b8 0fc0 81de │
│ 16:29 carol hello both of you                        ││ ● carol                    │
│ 16:29 alice welcome carol                            ││   a8a8 eae0 9de5 a3b4 dd8a │
╰──────────────────────────────────────────────────────╯╰────────────────────────────╯
╭──────────────────────────────────────────────────────────────────────────────────╮
│› type a message, or /help                                                        │
╰──────────────────────────────────────────────────────────────────────────────────╯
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

**Everyone else** (up to 16 people per room by default):

```bash
./fifochat -nick bob connect 192.168.1.20
```

People can join and leave at any time. Shortcuts: `fifochat host [port]`
opens the TUI already hosting. `fifochat serve [port]` runs only a relay,
with no UI, for example on a separate machine. `-max N` sets how many
people a relay you start lets in (2–64).

| Key / command       | What it does |
|---------------------|--------------|
| `ctrl+r`            | Toggle hosting: start the relay and join it, or stop the relay |
| `/host [port]`      | Start the relay (default port 7777) and join it |
| `/serve [port]`     | Start only the relay, in the background |
| `/stop`             | Stop the relay. This disconnects everyone and deletes its FIFOs |
| `/connect host[:p]` | Join a relay |
| `/leave`, `ctrl+x`  | Leave the current chat |
| `/who`              | List the people in the room and their safety codes |
| `/nick name`        | Change your name. Your name is sent encrypted |
| `/fp`               | Show the safety code you share with each person |
| `/clear`, `/help`   | Clear the screen, or list the commands |
| `/quit`, `ctrl+c`   | Leave, stop the relay, and exit |
| `pgup`/`pgdn`, `↑`/`↓` | Scroll the chat, or recall lines you sent |

The relay keeps running until you stop it. When the last person leaves a
room, the room is deleted, and the next person to connect starts a new one.

## How it works

```
             ┌──────────── relay ─────────────┐
 alice  #1 ──┤  "TO 2,3 MSG …"  ──►  FIFO 2 ──┼──► bob    #2
             │                  ──►  FIFO 3 ──┼──► carol  #3
             └────────────────────────────────┘
```

- **Relay:** the people connected to a relay form one room. The room is a
  private temp directory (in RAM where possible) with one FIFO per member,
  named after the ID the relay gives them. A client addresses each line to
  some members (`TO 2,3 …`) or to everyone (`ALL …`). The relay writes the
  line into those members' FIFOs as `FROM <sender> …`, and each member's FIFO
  is sent to their socket. Someone who leaves has their FIFO deleted, and
  the rest are told. When the room is full, newcomers are turned away.
- **Handshake:** each person makes a new age X25519 keypair when they
  connect. It exists only in memory. On joining, the relay tells you who is
  already present, and **your client starts a key exchange with each of
  them**: `HELLO fifochat/2 <pubkey>`, answered by their `HELLO`, then
  `READY` both ways. People already in the room are told someone is joining
  but **do not exchange keys again with each other**. Their existing pairs
  and keys are left exactly as they were.
- **Messages:** a message is encrypted with age once, to the keys of
  everyone whose exchange with you has finished, and sent only to them.
  Anyone still mid-exchange doesn't get it, and the app tells you so.
  Nicknames are sent the same way. The relay only ever sees public keys and
  ciphertext.
- **Ephemeral:** messages are kept only on screen and in memory. They are
  erased when you leave the chat, along with your keys. Nothing is written
  to disk except the FIFOs, which hold no content once read and are deleted.
- Control and bidi-override characters in incoming text are stripped, so a
  peer cannot send terminal escape sequences or visually reorder text.

## Security notes

- The relay passes the public keys between clients, so a malicious relay
  could swap them (a man-in-the-middle attack). For each person in the
  room, you see a **safety code**: a hash of your key and theirs. They see
  the same code for you. Compare it by voice or in person. If it matches,
  nobody is between you and that person. With several people, check each
  person you care about.
- age encrypts but doesn't prove who sent a message. Anyone who knows your
  public key can encrypt to you, and that includes the relay, which forwards
  every key. The sender ID on each message also comes from the relay. So a
  malicious relay can't read the chat, but it could inject messages that
  look like they come from someone in the room. The safety codes protect
  against eavesdropping, not against injected messages.
- The traffic is plain TCP. Anyone on the network can see when messages are
  sent and how big they are, but not what they say.

## Tests

```bash
go test -race ./...
```

The tests run a real relay with several clients. They check that a newcomer
exchanges keys with everyone present, that existing pairs are never
renegotiated, that only people with a finished exchange receive messages,
that a person's FIFO is deleted when they leave, that the room limit is
enforced, and that stopping the relay deletes the room.
