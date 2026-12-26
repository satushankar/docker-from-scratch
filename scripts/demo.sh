#!/bin/sh
# Proof that mydocker works. Run inside the Linux VM, from the project folder:
#   sudo sh scripts/demo.sh
set -u
cd "$(dirname "$0")/.."
M=/tmp/mydocker
go build -o "$M" . || exit 1
failed=0
check() { # check "<what it proves>" <command...>
    what=$1; shift
    if "$@"; then echo "OK    $what"; else echo "FAIL  $what"; failed=1; fi
}
has() { echo "$1" | grep -q "$2"; } # has "<text>" "<pattern>" (never pipe mydocker into grep -q: it stops reading early)

echo "== pull a real image from Docker Hub"
$M pull alpine || exit 1
out=$($M pull alpine)
check "second pull reuses the layers it has" has "$out" "already here"
echo "images: $($M images | tr '\n' ' ')"

echo "== run"
h=$($M run alpine hostname)
check "own hostname: '$h' (the VM is '$(hostname)')" [ "$h" = container ]
p=$($M run alpine sh -c 'echo $$')
check "own process list: the container's shell is PID $p" [ "$p" = 1 ]
n=$($M run alpine ps -o pid | tail -n +2 | wc -l)
check "ps inside sees $n process (the VM has $(ps -e --no-headers | wc -l))" [ "$n" -eq 1 ]
os=$($M run alpine sh -c '. /etc/os-release; echo $NAME')
check "own files: '$os' inside, '$(. /etc/os-release; echo $NAME)' outside" [ "$os" = "Alpine Linux" ]
out=$(echo 'echo default command works' | $M run alpine)
check "the image's default command runs when none is given" has "$out" "default command works"
check "the exit code comes back out" sh -c "$M run alpine sh -c 'exit 7'; [ \$? -eq 7 ]"

echo "== limits and cleanup"
out=$($M run alpine sh -c 'for i in $(seq 30); do sleep 2 & done; wait' 2>&1)
check "pids limit: starting 30 processes fails ($(echo "$out" | grep -m1 -o "can't fork.*"))" has "$out" "can't fork"
$M run alpine sh -c 'echo hi > /made-inside'
check "a file made at / inside is not at / on the VM" [ ! -e /made-inside ]
rm -f /var/lib/mydocker/images/library/alpine/latest/rootfs/made-inside
check "the container's mounts never reach the VM" sh -c "! grep -q mydocker /proc/mounts"
check "the cgroup folder is removed after the run" sh -c "! ls /sys/fs/cgroup | grep -q mydocker"

[ $failed -eq 0 ] && echo "all checks passed" || { echo "some checks failed"; exit 1; }
