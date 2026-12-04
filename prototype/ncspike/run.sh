#!/bin/bash
# PROTOTYPE - 用真实 rclone 跑 ncspike。用法: RCLONE=/path/to/rclone ncspike/run.sh
set -u
cd "$(dirname "$0")/.."
RCLONE=${RCLONE:-rclone}
T=$(mktemp -d); trap 'kill $PID 2>/dev/null; rm -rf "$T"' EXIT
export RCLONE_CONFIG="$T/rclone.conf"; touch "$RCLONE_CONFIG"
R=":webdav,url='http://127.0.0.1:18080/dav/files/u',vendor=nextcloud,nextcloud_chunk_size=64Mi:"
go build -o "$T/srv" ./ncspike || exit 1
start() { env "$@" "$T/srv" >"$T/srv.log" 2>&1 & PID=$!; sleep 1; }
stop()  { kill $PID; wait $PID 2>/dev/null; }
step()  { echo; echo "### $*"; }
dd if=/dev/urandom of="$T/big.bin" bs=1048576 count=200 2>/dev/null
touch -t 202401020304 "$T/big.bin"
echo old > "$T/small.txt"

step "1. 200 MiB 分块上传，第 2 块首次返回 500"
start FAIL_CHUNK=2
"$RCLONE" copy "$T/big.bin" "$R" --low-level-retries 3 --retries 1 -v 2>&1 | grep -E 'ERROR|Copied|Failed' ; echo "退出码 ${PIPESTATUS[0]}"
grep -E 'uploads' "$T/srv.log" | cut -c17-
step "2. 修改时间、哈希和内容校验"
"$RCLONE" lsl "$R"; "$RCLONE" check "$T" "$R" --include big.bin --one-way 2>&1 | grep -E 'differences|matching|ERROR|hash'
"$RCLONE" hashsum sha1 "$R" --include big.bin; shasum "$T/big.bin" | cut -c1-40
step "3. Range 读取"
"$RCLONE" cat "$R/big.bin" --offset 100000001 --count 5000 | cmp - <(tail -c +100000002 "$T/big.bin" | head -c 5000) && echo "区间内容一致"
grep -E 'GET .*Range' "$T/srv.log" | cut -c17- | tail -1
step "4. 移动、目录移动、配额"
"$RCLONE" moveto "$R/big.bin" "$R/d1/renamed.bin" && "$RCLONE" moveto "$R/d1" "$R/d2" && "$RCLONE" lsf -R "$R"
"$RCLONE" about "$R"
grep -cE ' (PUT|GET) .*renamed' "$T/srv.log" | sed 's/^/移动时产生的 PUT 或 GET 次数: /'
stop

step "5. 小文件覆盖失败（普通 PUT 返回 500）"
start FAIL_PUT=small.txt
"$RCLONE" copy "$T/small.txt" "$R" ; echo "覆盖前: $("$RCLONE" lsf "$R")"
echo newer-content > "$T/small.txt"
"$RCLONE" copy "$T/small.txt" "$R" --retries 1 --low-level-retries 1 >/dev/null 2>&1; echo "覆盖的退出码 $?"
echo "覆盖失败后: [$("$RCLONE" lsf "$R")]（空表示旧文件已被 rclone 删除）"
grep -E ' (PUT|DELETE) ' "$T/srv.log" | cut -c17-
