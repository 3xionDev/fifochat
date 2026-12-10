#!/usr/bin/env bash
# fifochat: an ephemeral, end-to-end encrypted, two-person terminal chat.
#
#   fifochat serve   [port]                 start a relay on this machine
#   fifochat connect <host> [port] [nick]   join a relay (use 127.0.0.1 on the host)
#
# The relay is two named pipes (FIFOs) exposed on a TCP port. It only
# forwards lines between the two clients and never sees a key or plaintext.
# Each client makes a fresh age keypair, swaps public keys in a handshake,
# and from then on sends only age ciphertext. Keys and FIFOs live in a
# private temp directory (RAM-backed when possible) that is wiped on exit.

set -u
umask 077

PROTO="fifochat/1"
DEFAULT_PORT=7777
SELF=$(cd "$(dirname "$0")" && pwd)/$(basename "$0")

die()  { printf 'fifochat: %s\n' "$*" >&2; exit 1; }
have() { command -v "$1" >/dev/null 2>&1; }
note() { printf '\033[2m* %s\033[0m\n' "$*" >&2; }

usage() {
  sed -n '2,6p' "$SELF" | sed 's/^# \{0,1\}//'
  exit "${1:-0}"
}

# Private, preferably RAM-backed, working directory.
make_tmpdir() {
  local base=${XDG_RUNTIME_DIR:-}
  [ -n "$base" ] && [ -d "$base" ] && [ -w "$base" ] || base=/dev/shm
  [ -d "$base" ] && [ -w "$base" ] || base=${TMPDIR:-/tmp}
  mktemp -d "$base/fifochat.XXXXXXXX" || die "cannot create a temp directory"
}

wipe_dir() {
  local d=$1
  [ -n "$d" ] && [ -d "$d" ] || return 0
  if have shred; then
    find "$d" -type f -exec shred -u {} + 2>/dev/null
  fi
  rm -rf "$d"
}

valid_port() {
  case $1 in ''|*[!0-9]*) return 1 ;; esac
  [ "$1" -ge 1 ] && [ "$1" -le 65535 ]
}

local_ips() {
  if have hostname && hostname -I >/dev/null 2>&1; then
    hostname -I | tr ' ' '\n' | grep -E '^[0-9]+\.'
  elif have ip; then
    ip -4 -o addr show scope global | awk '{sub(/\/.*/, "", $4); print $4}'
  elif have ipconfig; then
    for i in en0 en1 en2; do ipconfig getifaddr "$i" 2>/dev/null; done
  fi
}

# ----------------------------------------------------------------- relay ---

# Runs once per TCP connection, spawned by socat/ncat with the socket on
# stdin/stdout. Claims slot "a" or "b" and joins the socket to the FIFOs:
#   <dir>/a  carries lines addressed to client a
#   <dir>/b  carries lines addressed to client b
relay_slot() {
  local dir=${FIFOCHAT_DIR:?} me peer
  if mkdir "$dir/slot.a" 2>/dev/null; then me=a; peer=b
  elif mkdir "$dir/slot.b" 2>/dev/null; then me=b; peer=a
  else
    printf 'SRV full\n'
    exit 0
  fi
  echo $$ > "$dir/slot.$me/pid"
  printf 'SRV joined %s\n' "$me" >> "$dir/events"

  cat "$dir/$me" & local out=$!          # FIFO -> socket
  cat <&0 > "$dir/$peer" & local in=$!   # socket -> peer's FIFO
  trap 'kill $out $in 2>/dev/null; exit 0' TERM INT HUP

  wait $in                               # client hung up
  printf 'SRV left\n' > "$dir/$peer"     # tell the other side
  kill $out 2>/dev/null
  printf 'SRV left %s\n' "$me" >> "$dir/events"
  : > "$dir/done"
}

serve() {
  local port=${1:-$DEFAULT_PORT}
  valid_port "$port" || die "bad port: $port"

  SRV_DIR=$(make_tmpdir); local dir=$SRV_DIR
  mkfifo "$dir/a" "$dir/b" || die "mkfifo failed"
  : > "$dir/events"
  # Hold both pipes open read-write so neither side ever blocks on open()
  # and lines sent before the peer joins wait in the pipe buffer.
  exec 3<>"$dir/a" 4<>"$dir/b"

  export FIFOCHAT_DIR=$dir FIFOCHAT_SELF=$SELF
  if have socat; then
    socat "TCP-LISTEN:$port,reuseaddr,fork" \
          SYSTEM:'exec "$FIFOCHAT_SELF" _slot' 2>/dev/null &
    SRV_LPID=$!
  elif have ncat; then
    ncat -lk "$port" --sh-exec 'exec "$FIFOCHAT_SELF" _slot' 2>/dev/null &
    SRV_LPID=$!
  else
    wipe_dir "$dir"
    die "serve needs socat or ncat (nmap's netcat) installed"
  fi

  cleanup_server() {
    trap - EXIT INT TERM HUP
    local p
    for p in "$SRV_DIR"/slot.*/pid; do
      [ -f "$p" ] && kill "$(cat "$p")" 2>/dev/null
    done
    kill "$SRV_LPID" 2>/dev/null
    wait "$SRV_LPID" 2>/dev/null
    exec 3>&- 4>&-
    wipe_dir "$SRV_DIR"
    note "relay closed; nothing was kept"
  }
  trap cleanup_server EXIT
  trap 'exit 0' INT TERM HUP

  sleep 0.3
  kill -0 "$SRV_LPID" 2>/dev/null || die "could not listen on port $port (in use?)"

  note "relay listening on port $port"
  note "you:   fifochat connect 127.0.0.1 $port"
  local ip
  for ip in $(local_ips); do note "peer:  fifochat connect $ip $port"; done
  note "the relay forwards ciphertext only. Ctrl-C to shut it down."

  local seen=0 line n
  while kill -0 "$SRV_LPID" 2>/dev/null; do
    n=0
    while IFS= read -r line; do
      n=$((n + 1))
      [ "$n" -le "$seen" ] && continue
      case $line in
        "SRV joined "*) note "client ${line#SRV joined } connected" ;;
        "SRV left "*)   note "client ${line#SRV left } disconnected" ;;
      esac
      seen=$n
    done < "$dir/events"
    [ -e "$dir/done" ] && { note "session over"; sleep 0.5; break; }
    sleep 0.3
  done
}

# ---------------------------------------------------------------- client ---

b64enc() { base64 | tr -d '\n'; }
if printf 'QQ==' | base64 -d >/dev/null 2>&1; then
  b64dec() { base64 -d; }
else
  b64dec() { base64 -D; }
fi
sha256() { if have sha256sum; then sha256sum; else shasum -a 256; fi | cut -d' ' -f1; }

valid_pubkey() { [[ $1 =~ ^age1[02-9ac-hj-np-z]{58}$ ]]; }
valid_b64()    { [[ $1 =~ ^[A-Za-z0-9+/]+=*$ ]]; }

# Strip control characters so a peer cannot inject terminal escape codes.
sanitize() { LC_ALL=C tr -d '\000-\010\013-\037\177'; }

encrypt() { printf '%s' "$1" | age -e -r "$PEER_KEY" 2>/dev/null | b64enc; }
decrypt() { printf '%s' "$1" | b64dec 2>/dev/null | age -d -i "$DIR/key" 2>/dev/null | sanitize; }

send() { printf '%s\n' "$*" >&4; }

# Read one frame (with optional timeout). Sets FTYPE/FBODY.
read_frame() {
  local line
  if [ -n "${1:-}" ]; then IFS= read -r -t "$1" line <&5 || return 1
  else IFS= read -r line <&5 || return 1; fi
  FTYPE=${line%% *}
  FBODY=${line#"$FTYPE"}; FBODY=${FBODY# }
}

PROMPT_STR=$'\033[1m> \033[0m'
show() {  # show <text>: print above the prompt
  if [ -t 1 ]; then printf '\r\033[K%s\n%s' "$1" "$PROMPT_STR"
  else printf '%s\n' "$1"; fi
}

receiver() {
  local peer_nick="peer" text
  while read_frame; do
    case $FTYPE in
      MSG)
        valid_b64 "$FBODY" || continue
        text=$(decrypt "$FBODY") || { show $'\033[31m! undecryptable message dropped\033[0m'; continue; }
        show "$(printf '\033[2m%s\033[0m \033[36m%s\033[0m: %s' "$(date +%H:%M)" "$peer_nick" "$text")"
        ;;
      NICK)
        valid_b64 "$FBODY" || continue
        text=$(decrypt "$FBODY" | tr -d ' ' | cut -c1-24) || continue
        [ -n "$text" ] || continue
        show $'\033[2m* peer is '"$text"$'\033[0m'
        peer_nick=$text
        ;;
      BYE) show $'\033[2m* '"$peer_nick"$' left the chat\033[0m'; break ;;
      SRV)
        case $FBODY in left) show $'\033[2m* '"$peer_nick"$' disconnected\033[0m'; break ;; esac ;;
    esac
  done
  [ "$FTYPE" = BYE ] || [ "$FTYPE" = SRV ] || show $'\033[2m* connection closed\033[0m'
  kill -USR1 "$MAIN_PID" 2>/dev/null
}

connect() {
  local host=${1:-} port=${2:-$DEFAULT_PORT} nick=${3:-${USER:-anon}}
  [ -n "$host" ] || usage 1
  valid_port "$port" || die "bad port: $port"
  have age && have age-keygen || die "age and age-keygen are required (https://age-encryption.org)"
  nick=$(printf '%s' "$nick" | sanitize | tr -d ' ' | cut -c1-24)

  DIR=$(make_tmpdir)
  MAIN_PID=$$
  PIDS=""
  cleanup_client() {
    trap - EXIT INT TERM HUP USR1
    { send BYE; } 2>/dev/null
    { exec 4>&- 5<&-; } 2>/dev/null
    [ -n "$PIDS" ] && kill $PIDS 2>/dev/null
    wipe_dir "$DIR"
    [ -t 1 ] && printf '\r\033[K'
    note "session ended; keys destroyed"
  }
  trap cleanup_client EXIT
  trap 'exit 0' INT TERM HUP USR1
  trap '' PIPE

  # Fresh identity for this session only.
  age-keygen -o "$DIR/key" >/dev/null 2>&1 || die "age-keygen failed"
  MY_KEY=$(age-keygen -y "$DIR/key") || die "could not read public key"

  # Local FIFOs bridged to the socket.
  mkfifo "$DIR/tx" "$DIR/rx" || die "mkfifo failed"
  { exec 3<>"/dev/tcp/$host/$port"; } 2>/dev/null || die "cannot reach $host:$port"
  cat <&3 > "$DIR/rx" 2>/dev/null & PIDS="$PIDS $!"
  cat "$DIR/tx" >&3 2>/dev/null & PIDS="$PIDS $!"
  exec 4>"$DIR/tx" 5<"$DIR/rx" 3>&-

  # ---- handshake ----------------------------------------------------------
  #   -> HELLO fifochat/1 <my age pubkey>
  #   <- HELLO fifochat/1 <peer age pubkey>
  #   -> READY             (I hold your key)
  #   <- READY             (you hold mine)
  note "connected to $host:$port; waiting for the other person..."
  send "HELLO $PROTO $MY_KEY"

  PEER_KEY=""
  local got_ready=0
  while [ -z "$PEER_KEY" ] || [ $got_ready -eq 0 ]; do
    read_frame || die "connection closed during handshake"
    case $FTYPE in
      HELLO)
        set -- $FBODY
        [ "${1:-}" = "$PROTO" ] || die "peer speaks a different protocol: ${1:-?}"
        valid_pubkey "${2:-}" || die "peer sent an invalid public key"
        [ "$2" != "$MY_KEY" ] || die "peer echoed our own key; aborting"
        [ -z "$PEER_KEY" ] || die "peer sent a second key; aborting"
        PEER_KEY=$2
        send READY
        ;;
      READY) [ -n "$PEER_KEY" ] || die "READY before HELLO; aborting"; got_ready=1 ;;
      SRV)
        case $FBODY in
          full) die "that relay already has two people in it" ;;
          left) die "the other person left during the handshake" ;;
        esac ;;
      BYE) die "the other person left during the handshake" ;;
      *) die "unexpected frame during handshake: $FTYPE" ;;
    esac
  done

  local fp
  fp=$(printf '%s\n' "$MY_KEY" "$PEER_KEY" | sort | tr -d '\n' | sha256 | cut -c1-20 | sed 's/..../& /g; s/ $//')
  note "keys exchanged, end-to-end encryption is on"
  note "safety code: $fp  (compare it with your peer out-of-band)"
  note "type a message and press Enter. /fp shows the code again, /quit leaves"

  send "NICK $(encrypt "$nick")"

  receiver & PIDS="$PIDS $!"

  local line rflag=""
  [ -t 0 ] && rflag="-e"
  while :; do
    if [ -t 1 ]; then printf '%s' "$PROMPT_STR"; fi
    IFS= read -r $rflag line || break
    [ -t 1 ] && printf '\033[1A\r\033[K'
    case $line in
      '') continue ;;
      /quit|/exit) break ;;
      /fp) note "safety code: $fp"; continue ;;
    esac
    send "MSG $(encrypt "$line")"
    if [ -t 1 ]; then
      printf '\033[2m%s\033[0m \033[33m%s\033[0m: %s\n' "$(date +%H:%M)" "$nick" "$(printf '%s' "$line" | sanitize)"
    fi
  done
}

case ${1:-} in
  serve)   shift; serve "$@" ;;
  connect) shift; connect "$@" ;;
  _slot)   relay_slot ;;
  -h|--help|help) usage 0 ;;
  *) usage 1 ;;
esac
