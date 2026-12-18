# deploy/local/stack.lib.sh: the operator stack's component table and the
# safe pid handling shared by scripts/stack-{up,down,status}.sh. Sourced (not
# run) after ROOT is set; it sources chain.env and stack.env itself.
#
# A component's process is "ours" only when run/pids/NAME.pid names a live
# process whose /proc/<pid>/comm is the expected one and whose cmdline holds
# the component's unique marker (its loopback listen address, or the signer's
# script path). Nothing else is ever signalled.

# shellcheck source=chain.env
source "$ROOT/deploy/local/chain.env"
# shellcheck source=stack.env
source "$ROOT/deploy/local/stack.env"

RUN=$ROOT/run
PIDS=$RUN/pids
LOGS=$RUN/logs

# Start order (third_party/zkapi/docs/deployment.md "Runtime", compose.yml):
# indexer, (db init), signer, challenger, then keyd, serverd, attest, edge.
STACK_COMPONENTS=(indexer signer challenger keyd serverd attest edge)

# comm_of NAME: the expected /proc/<pid>/comm values (space-separated; the
# kernel truncates comm to 15 bytes; node 24 renames its main thread).
comm_of() {
  case "$1" in
    indexer) echo zkapi-indexerd ;;
    signer) echo "node MainThread" ;;
    challenger) echo zkapi-challenge ;;
    keyd) echo keyd ;;
    serverd) echo zkapi ;;
    attest) echo attest ;;
    edge) echo edge ;;
    *) return 1 ;;
  esac
}

# marker_of NAME: a string only our instance has on its command line.
marker_of() {
  case "$1" in
    indexer) echo "--listen 127.0.0.1:$INDEXER_PORT" ;;
    signer) echo "$RUN/signer/server.mjs" ;;
    challenger) echo "--status-listen 127.0.0.1:$CHALLENGER_STATUS_PORT" ;;
    keyd) echo "--listen 127.0.0.1:$KEYD_PORT" ;;
    serverd) echo "--listen 127.0.0.1:$SERVERD_PORT" ;;
    attest) echo "--listen 127.0.0.1:$ATTEST_PORT" ;;
    edge) echo "--server-listen 127.0.0.1:$SERVERD_TLS_PORT" ;;
    *) return 1 ;;
  esac
}

# ports_of NAME: the loopback ports the component listens on.
ports_of() {
  case "$1" in
    indexer) echo "$INDEXER_PORT" ;;
    signer) echo "$SIGNER_PORT" ;;
    challenger) echo "$CHALLENGER_STATUS_PORT" ;;
    keyd) echo "$KEYD_PORT" ;;
    serverd) echo "$SERVERD_PORT" ;;
    attest) echo "$ATTEST_PORT" ;;
    edge) echo "$RPC_TLS_PORT $SERVERD_TLS_PORT $INDEXER_TLS_PORT $KEYD_TLS_PORT $VERIFIER_TLS_PORT" ;;
    *) return 1 ;;
  esac
}

# pid_from_file NAME: the pid recorded in run/pids/NAME.pid, or nothing.
pid_from_file() {
  local f=$PIDS/$1.pid
  [ -f "$f" ] || return 1
  local pid
  pid=$(tr -dc '0-9' < "$f")
  [ -n "$pid" ] || return 1
  echo "$pid"
}

# is_ours NAME PID: PID is alive and is our NAME process.
is_ours() {
  local name=$1 pid=$2 comm cmdline c ok=1
  kill -0 "$pid" 2>/dev/null || return 1
  comm=$(cat "/proc/$pid/comm" 2>/dev/null) || return 1
  for c in $(comm_of "$name"); do
    [ "$comm" = "$c" ] && ok=0
  done
  [ "$ok" = 0 ] || return 1
  cmdline=$(tr '\0' ' ' < "/proc/$pid/cmdline" 2>/dev/null) || return 1
  [[ " $cmdline " == *" $(marker_of "$name") "* ]]
}

# our_pid NAME: prints the pid when run/pids/NAME.pid names our live process.
our_pid() {
  local pid
  pid=$(pid_from_file "$1") || return 1
  is_ours "$1" "$pid" || return 1
  echo "$pid"
}

# stop_component NAME: TERM (then KILL after 10 s) our process; a pidfile
# naming anything else is removed without signalling it.
stop_component() {
  local name=$1 pid
  if ! pid=$(pid_from_file "$name"); then
    rm -f "$PIDS/$name.pid" "$PIDS/$name.fp"
    return 0
  fi
  if ! is_ours "$name" "$pid"; then
    if kill -0 "$pid" 2>/dev/null; then
      echo "[stack] $name: pid $pid is not ours; removing the stale pidfile only"
    fi
    rm -f "$PIDS/$name.pid" "$PIDS/$name.fp"
    return 0
  fi
  kill -TERM "$pid" 2>/dev/null || true
  for _ in $(seq 100); do
    kill -0 "$pid" 2>/dev/null || break
    sleep 0.1
  done
  if kill -0 "$pid" 2>/dev/null; then
    echo "[stack] $name: pid $pid ignored TERM for 10s; sending KILL" >&2
    kill -KILL "$pid" 2>/dev/null || true
    for _ in $(seq 50); do
      kill -0 "$pid" 2>/dev/null || break
      sleep 0.1
    done
  fi
  rm -f "$PIDS/$name.pid" "$PIDS/$name.fp"
  echo "[stack] stopped $name ($pid)"
}

# port_listening PORT: something listens on PORT (any local address).
port_listening() {
  [ -n "$(ss -ltnH "( sport = :$1 )" 2>/dev/null)" ]
}
