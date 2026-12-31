![docker-from-scratch](_assets/banner.svg)

# docker-from-scratch

A tiny Docker in Go (standard library only, no Docker installed anywhere).
I built it to learn what a container really is when I type `docker run`.

It **pulls real images from Docker Hub** and runs them in containers:

```
$ sudo ./mydocker pull alpine
$ sudo ./mydocker run alpine /bin/sh
/ # hostname
container
/ # ps
PID   USER     TIME  COMMAND
    1 root      0:00 /bin/sh
    7 root      0:00 ps
```

## What a container is, in 3 ideas

A container is **not a small virtual machine**. It is a normal Linux process that the kernel lies to:

1. **Namespaces: what it can see.** The kernel gives the process its own copy of some things:
   - **UTS**: its own hostname (`container`),
   - **PID**: its own process numbers (it is PID 1 and sees only its children),
   - **mount**: its own list of mounts (its `/proc` never shows up on the host).
2. **chroot: which files it gets.** The process's `/` is changed to the image's folder. It sees Alpine's files, not the host's.
3. **cgroups: how much it may use.** A folder in `/sys/fs/cgroup` with limit files. Here: at most 20 processes (`pids.max`).

And an **image** is just a list of `.tar.gz` layers plus a small config (default command, environment). Unpack the layers in order and you have the folder to `chroot` into.

## One `run`, step by step

```mermaid
flowchart LR
    A["mydocker run alpine sh"] -->|read config.json| B[(image: rootfs + Cmd + Env)]
    A -->|mkdir + pids.max=20| C[/sys/fs/cgroup/mydocker-PID/]
    A -->|"re-run itself as 'child' with CLONE_NEWUTS + NEWPID + NEWNS, inside the cgroup"| D[child]
    D -->|sethostname, chroot, mount /proc and /dev| E["exec sh (PID 1)"]
    E -->|exits| F[remove cgroup, pass exit code on]
```

In one line: *`run` starts itself again in new namespaces and inside a cgroup; that copy moves into the image's folder, mounts `/proc`, and then turns into your command.*

## One `pull`, step by step

```mermaid
flowchart LR
    A["mydocker pull alpine"] -->|GET manifest| R[registry-1.docker.io]
    R -->|401 + where to get a token| T[auth.docker.io/token]
    T -->|anonymous token| A
    A -->|index: pick linux/arm64| M[image manifest]
    M -->|config + layers, each by sha256 digest| L[(blobs/sha256/…)]
    L -->|check digest, untar in order, apply whiteouts| F[rootfs]
```

## Commands

| Command | What it does | From |
|---|---|---|
| `run <image> [cmd...]` | run a command in new UTS/PID/mount namespaces, chrooted into the image, with a 20-process limit | tutorial (+ images, cgroup v2) |
| `pull <image>[:tag]` | download an image from Docker Hub and unpack it | **beyond** |
| `images` | list pulled images | **beyond** |

## Beyond the tutorial: pull real images

The tutorial ([containers from scratch](https://github.com/lizrice/containers-from-scratch)) runs a command inside a folder that you must prepare by hand. I added a real `pull`:

- **Registry login.** Docker Hub answers the first request with `401` and a `WWW-Authenticate` header that says where to get a token. `pull` reads it, gets an anonymous token and tries again.
- **Right CPU.** The first manifest is an *index* with one image per platform. `pull` picks `linux/<this CPU>` (arm64 on an Apple Silicon Mac's VM).
- **Digests.** Every blob is named by the SHA-256 of its bytes. `pull` checks each download (and each manifest asked for by digest). A blob that does not match is thrown away. Blobs that are already there are not downloaded again.
- **Layers and whiteouts.** Layers are unpacked in order. A file named `.wh.x` in a layer deletes `x` from the layers below; `.wh..wh..opq` empties a folder.
- **Safe unpacking.** Layers come from the internet. A tar entry may not use an absolute path, `..`, or a path through a symlink, so it can never write outside the image folder.
- **Safe swap.** Layers are unpacked into `rootfs.new` and swapped in at the end. A pull that fails half way never breaks the image you had.
- **Image config.** `run` uses the image's default command, environment and working folder, like `docker run`.

Also changed from the tutorial:

- **cgroup v2.** The tutorial uses cgroup v1 (`/sys/fs/cgroup/pids/...`); current Ubuntu has only v2. The child is started **inside** the cgroup by the kernel (`CLONE_INTO_CGROUP`, via Go's `UseCgroupFD`), so there is no moment where it runs without the limit.
- **Your command is PID 1.** After the setup, the child `exec`s your command, like Docker does. The command is looked up **after** `chroot`, in the image's `PATH`.
- **A small `/dev`** (`null`, `zero`, `urandom`) on a tmpfs, because many programs need `/dev/null`.

## Proof

`sudo sh scripts/demo.sh` inside the VM, starting with an empty image store:

```
== pull a real image from Docker Hub
pulling library/alpine:latest
  image for linux/arm64: sha256:b5ac4df5e996
  sha256:d465dffe275a: downloaded 0.0 MB
  sha256:a41bd753a09b: downloaded 4.2 MB
pulled library/alpine:latest (1 layers), default command [/bin/sh]
OK    second pull reuses the layers it has
images: alpine:latest
== run
OK    own hostname: 'container' (the VM is 'lima-docker-lab')
OK    own process list: the container's shell is PID 1
OK    ps inside sees 1 process (the VM has 108)
OK    own files: 'Alpine Linux' inside, 'Ubuntu' outside
OK    the image's default command runs when none is given
OK    the exit code comes back out
== limits and cleanup
OK    pids limit: starting 30 processes fails (can't fork: Resource temporarily unavailable)
OK    a file made at / inside is not at / on the VM
OK    the container's mounts never reach the VM
OK    the cgroup folder is removed after the run
all checks passed
```

A bigger image works too (Ubuntu's `bin -> usr/bin` links survive unpacking):

```
$ sudo ./mydocker pull ubuntu:24.04
  sha256:db78941d81a2: downloaded 29.0 MB
$ sudo ./mydocker run ubuntu:24.04 sh -c '. /etc/os-release; echo $PRETTY_NAME'
Ubuntu 24.04.5 LTS
```

The tests (`go test ./...`) use a fake registry (`net/http/httptest`), so they need no network: token flow, platform choice, whiteouts, cached layers, a tampered layer is rejected, a failed pull keeps the old image, and three ways a layer could try to escape its folder.

## Run it

Containers need a Linux kernel. On a Mac, `scripts/lab.sh` makes a small Ubuntu VM with [Lima](https://lima-vm.io) (no Docker or containerd inside) and installs Go in it:

```bash
LIMA_HOME=/Volumes/MyDrive/lima ./scripts/lab.sh      # LIMA_HOME is optional: where the VM disk goes
limactl shell --workdir "$PWD" docker-lab
# now inside the VM:
go build -o mydocker .
sudo ./mydocker pull alpine
sudo ./mydocker run alpine /bin/sh
go test ./...
sudo sh scripts/demo.sh
```

On a Linux machine, skip the VM: `go build -o mydocker . && sudo ./mydocker pull alpine`.

## Limits

- No network namespace: the container uses the host's network.
- No copy-on-write layers (overlayfs): changes inside a container stay in the image folder until the next `pull`.
- No `exec`, `ps` or `stop` for running containers; no user namespaces, so it needs `sudo`.
- Only Docker Hub, only gzip layers; device files in layers are skipped. Anonymous pulls are rate-limited by Docker Hub.

## Structure

```
main.go          Part 1: run / child (namespaces, chroot, /proc, /dev, cgroup v2) · command line
pull.go          Part 2: registry, manifests, digests, layers, whiteouts, safe unpacking
pull_test.go     6 tests with a fake registry
scripts/lab.sh   make or start the Linux VM
scripts/demo.sh  the proof above
_assets/banner.svg
LICENSE          MIT (includes Liz Rice's notice for the adapted part)
```

## Credits

- Part 1 is adapted from [containers-from-scratch](https://github.com/lizrice/containers-from-scratch) by Liz Rice (MIT license), and her talk "Containers From Scratch".
- Found through [build-your-own-x](https://github.com/codecrafters-io/build-your-own-x) ("Build Your Own Container Using Less than 100 Lines of Go", Julian Friedman).
- [Docker Registry HTTP API](https://distribution.github.io/distribution/spec/api/) and the [OCI image spec](https://github.com/opencontainers/image-spec) (layers and whiteouts).

## My projects

1. [sentiment-analysis](https://github.com/satushankar/sentiment-analysis)
2. [online-shoppers-intention](https://github.com/satushankar/online-shoppers-intention)
3. [customer-segmentation](https://github.com/satushankar/customer-segmentation)
4. [digit-recognition](https://github.com/satushankar/digit-recognition)
5. gpt-from-scratch
6. rag-from-scratch
7. [git-from-scratch](https://github.com/satushankar/git-from-scratch)
8. **docker-from-scratch** (this one)
