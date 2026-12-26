#!/bin/sh
# Make (or start) the Linux VM this project runs in. Run it on the Mac.
# Containers need Linux kernel features (namespaces, cgroups), so macOS needs a VM.
# The VM disk (about 4 GB) goes in LIMA_HOME. To keep the Mac disk free, point it at
# an external drive:  LIMA_HOME=/Volumes/MyDrive/lima ./scripts/lab.sh
set -eu

export LIMA_HOME="${LIMA_HOME:-$HOME/.lima}"
NAME=docker-lab
PROJECT="$(cd "$(dirname "$0")/.." && pwd)"

if ! limactl list -q 2>/dev/null | grep -qx "$NAME"; then
    mkdir -p "$LIMA_HOME"
    # --containerd none: no Docker or containerd inside the VM; we build our own.
    limactl create --name="$NAME" --tty=false \
        --vm-type=vz --cpus=2 --memory=2 --disk=10 \
        --containerd=none \
        --mount-only="$PROJECT:w" \
        template:ubuntu-24.04
fi

limactl start "$NAME"
limactl shell "$NAME" sh -c 'command -v go >/dev/null || (sudo apt-get update -q && sudo apt-get install -y -q golang-go)'
limactl shell "$NAME" go version
echo "ready: limactl shell --workdir \"$PROJECT\" $NAME"
