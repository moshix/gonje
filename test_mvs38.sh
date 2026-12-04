#!/bin/sh
# test_mvs38.sh - exercise gonje against HOUCICS, the local MVS 3.8 NJE38 node.
# Runs one command, one message and one file send in batch mode as node MOSHIX,
# trying port 4001 and then 4002 on 127.0.0.1. Then writes gonje_mvs38.cnf for
# an interactive session. Results go to mvs38_test_results.txt.
cd "$(dirname "$0")" || exit 1

GONJE=./bin/gonje-0.9.5-darwin-arm64
OUT=mvs38_test_results.txt
HOST=127.0.0.1
NODE=HOUCICS
USER_ID=HERC01

: > "$OUT"
log() { echo "$*" | tee -a "$OUT"; }

run() {  # run <label> <port> <gonje args...>
    label=$1; port=$2; shift 2
    log ""
    log "=== $label (port $port) ==="
    log "\$ gonje -o local_node=MOSHIX ... remote_host_port=$port -verbose $*"
    start=$(date +%s)
    "$GONJE" -o local_node=MOSHIX local_IP=$HOST local_port=1751 \
        remote_host_name=$NODE remote_host_addr=$HOST remote_host_port=$port \
        -verbose "$@" >>"$OUT" 2>&1
    rc=$?
    log "exit code: $rc   elapsed: $(( $(date +%s) - start ))s"
    return $rc
}

log "gonje MVS 3.8 / NJE38 test, $(date)"
log "$($GONJE -v)"

PORT=""
for p in 4001 4002; do
    if run "cmd D T" "$p" -w 6 -c cmd $NODE D T; then PORT=$p; break; fi
done

if [ -z "$PORT" ]; then
    log ""
    log "No working link to $NODE on 4001 or 4002; stopping."
    exit 1
fi

run "cmd D A,L" "$PORT" -w 6 -c cmd $NODE D A,L

run "msg to $USER_ID" "$PORT" -c msg $NODE $USER_ID hello from gonje on macOS

TESTFILE=outbox/gonje_slide_test.txt
printf 'GONJE TEST FILE FROM MACOS\nSENT %s\nLINE 3 OF 3\n' "$(date)" > "$TESTFILE"
run "send file to $USER_ID" "$PORT" -c send "$(pwd)/$TESTFILE" $NODE $USER_ID

# Config for an interactive session as MOSHIX on the working port.
# Port 1751 so it can run beside the MSHX23 instance that holds 1750.
cat > gonje_mvs38.cnf <<CNF
# gonje_mvs38.cnf - interactive gonje as MOSHIX, linked to HOUCICS (NJE38 on MVS 3.8)
local_node=MOSHIX
local_IP=127.0.0.1
local_port=1751
send_dir=./outbox
recv_dir=./inbox
log_level=info
split_view=yes
panel_level=2

remote_host_name=HOUCICS
remote_host_addr=127.0.0.1
remote_host_port=$PORT
remote_keepalive=10
CNF

log ""
log "done; working port was $PORT"
log "interactive: ./bin/gonje-0.9.5-darwin-arm64 -f gonje_mvs38.cnf -log gonje_mvs38.log"
