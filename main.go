//go:build linux

// mydocker: a tiny container runtime in Go.
//
// Part 1 (this file) follows Liz Rice's "containers from scratch": run a command
// with its own hostname, its own process list and its own mounts, inside an
// image's folder, with a limit on how many processes it may start.
// Part 2 (pull.go) goes beyond the tutorial: pull real images from Docker Hub.
//
// Linux only, run as root:
//
//	sudo ./mydocker pull alpine
//	sudo ./mydocker run alpine /bin/sh
package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

const maxProcesses = "20" // the container may not have more processes than this

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	switch os.Args[1] {
	case "run":
		needRoot()
		run(os.Args[2:])
	case "child": // internal: the second half of "run", already inside the new namespaces
		child(os.Args[2], os.Args[3], os.Args[4:])
	case "pull":
		needRoot()
		if len(os.Args) != 3 {
			usage()
		}
		must(pull(os.Args[2]))
	case "images":
		must(images())
	default:
		usage()
	}
}

// run starts "mydocker child ..." again, but in new namespaces:
// UTS = own hostname, PID = own process numbers, NS = own mounts.
func run(args []string) {
	if len(args) < 1 {
		usage()
	}
	img, err := loadImage(args[0])
	must(err)
	command := args[1:]
	if len(command) == 0 {
		command = img.Cmd // like docker: no command given, use the image's default
	}
	if len(command) == 0 {
		die("no command given and the image has no default command")
	}

	// A cgroup is a folder in /sys/fs/cgroup; files in it set limits for its processes.
	cgroup := filepath.Join("/sys/fs/cgroup", fmt.Sprintf("mydocker-%d", os.Getpid()))
	must(os.Mkdir(cgroup, 0755))
	must(os.WriteFile(filepath.Join(cgroup, "pids.max"), []byte(maxProcesses), 0644))
	cgroupDir, err := os.Open(cgroup)
	must(err)

	cmd := exec.Command("/proc/self/exe", append([]string{"child", img.Rootfs, img.WorkingDir}, command...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Env = img.Env // only the image's variables, not the host's
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:   syscall.CLONE_NEWUTS | syscall.CLONE_NEWPID | syscall.CLONE_NEWNS,
		Unshareflags: syscall.CLONE_NEWNS, // Go also makes our mounts private, so they never reach the host
		UseCgroupFD:  true,                // the kernel starts the child inside the cgroup: no gap to escape the limit
		CgroupFD:     int(cgroupDir.Fd()),
	}
	err = cmd.Run()
	cgroupDir.Close()
	removeCgroup(cgroup)

	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		os.Exit(exitErr.ExitCode()) // pass the container's exit code on
	}
	must(err)
}

// child runs inside the new namespaces. It moves into the image's folder,
// mounts /proc and /dev, then becomes the user's command (which is PID 1 here).
func child(rootfs, workdir string, command []string) {
	must(syscall.Sethostname([]byte("container")))
	must(syscall.Chroot(rootfs))
	must(os.Chdir("/"))
	must(os.MkdirAll("/proc", 0555))
	must(syscall.Mount("proc", "/proc", "proc", 0, "")) // ps reads /proc: now it sees only our processes
	makeDev()
	if workdir != "" {
		must(os.Chdir(workdir))
	}
	path, err := exec.LookPath(command[0]) // after chroot, so it searches the image, not the host
	if err != nil {
		die(fmt.Sprintf("%s: not found in the image", command[0]))
	}
	must(syscall.Exec(path, command, os.Environ()))
}

// makeDev gives the container a small /dev. Many programs need /dev/null.
func makeDev() {
	must(os.MkdirAll("/dev", 0755))
	must(syscall.Mount("tmpfs", "/dev", "tmpfs", 0, "mode=755"))
	for name, minor := range map[string]int{"null": 3, "zero": 5, "urandom": 9} {
		path := "/dev/" + name
		must(syscall.Mknod(path, syscall.S_IFCHR|0666, 1<<8|minor)) // major 1 = memory devices
		must(os.Chmod(path, 0666))                                  // mknod obeys umask; set the mode again
	}
}

// removeCgroup deletes the cgroup folder. The kernel refuses while processes
// are still leaving it, so try a few times.
func removeCgroup(path string) {
	for i := 0; i < 50; i++ {
		if os.Remove(path) == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	fmt.Fprintln(os.Stderr, "warning: could not remove", path)
}

func needRoot() {
	if os.Geteuid() != 0 {
		die("run mydocker with sudo (namespaces, chroot and cgroups need root)")
	}
}

func usage() {
	die(`usage:
  mydocker pull <image>[:tag]          download an image from Docker Hub
  mydocker run <image>[:tag] [cmd...]  run a command in a container
  mydocker images                      list pulled images`)
}

func die(msg string) {
	fmt.Fprintln(os.Stderr, "error:", msg)
	os.Exit(1)
}

func must(err error) {
	if err != nil {
		die(err.Error())
	}
}
