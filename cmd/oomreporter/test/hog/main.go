// Command hog waits 5 seconds, then takes memory, 16 MiB at a time, until it holds as many MiB as
// its argument or a limit kills it. It is the workload of the oom-reporter's kind e2e lane; the wait
// lets the agent read the pod before its kill, which it would otherwise answer as Unknown.
//
//	hog <MiB>
//	hog <MiB> <name>...  first moves itself into a cgroup of 32 MiB at the path the names make,
//	                     below its own, as a job that names its cgroups to forge the kernel's
//	                     line would; it needs a privileged container
//
// With HOG_SPLIT_MIB set, it holds nothing itself and starts a child for each that many MiB, as a
// parallel build does, so no one process is large.
package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const step = 16 << 20

// splitEnv is how many MiB each child holds, and childEnv marks a child.
const (
	splitEnv = "HOG_SPLIT_MIB"
	childEnv = "HOG_CHILD"
)

// cgroupRoot is the container's own cgroup, in its cgroup namespace.
var cgroupRoot = "/sys/fs/cgroup"

func main() {
	mib, err := parse(os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, "hog:", err)
		os.Exit(2)
	}
	if os.Getenv(childEnv) != "" {
		held := hold(mib << 20)
		for {
			time.Sleep(time.Hour)
			_ = held
		}
	}
	if each, err := strconv.Atoi(os.Getenv(splitEnv)); err == nil && each > 0 {
		time.Sleep(5 * time.Second)
		if err := split(mib, each); err != nil {
			fmt.Fprintln(os.Stderr, "hog:", err)
			os.Exit(1)
		}
		fmt.Printf("hog: holding %d MiB in children of %d, not killed\n", mib, each)
		for {
			time.Sleep(time.Hour)
		}
	}
	var leaf string
	if names := os.Args[2:]; len(names) > 0 {
		if leaf, err = nest(names); err != nil {
			fmt.Fprintln(os.Stderr, "hog:", err)
			os.Exit(1)
		}
	}
	time.Sleep(5 * time.Second)
	var held [][]byte
	for len(held)*step < mib<<20 {
		held = append(held, hold(step))
		time.Sleep(50 * time.Millisecond)
	}
	fmt.Printf("hog: holding %d MiB, not killed\n", len(held)*step>>20)
	if leaf != "" {
		fmt.Print(state(leaf))
	}
	for {
		time.Sleep(time.Hour)
		_ = held
	}
}

// hold returns n bytes with every page written, since a page counts once it is.
func hold(n int) []byte {
	b := make([]byte, n)
	for i := 0; i < len(b); i += os.Getpagesize() {
		b[i] = 1
	}
	return b
}

// split starts a child holding each MiB until they hold mib together, at the rate one hog takes
// memory, and leaves them running.
func split(mib, each int) error {
	for held := 0; held < mib; held += each {
		//nolint:gosec // G204: the hog's own binary and a number.
		child := exec.Command(os.Args[0], strconv.Itoa(each))
		child.Env = append(os.Environ(), childEnv+"=1", "GOMAXPROCS=1")
		child.Stderr = os.Stderr
		if err := child.Start(); err != nil {
			return err
		}
		time.Sleep(time.Duration(each) * 50 * time.Millisecond / 16)
	}
	return nil
}

func parse(args []string) (mib int, err error) {
	if len(args) == 0 {
		return 0, errors.New("usage: hog <MiB> [<cgroup name>...]")
	}
	if mib, err = strconv.Atoi(args[0]); err != nil || mib <= 0 {
		return 0, errors.New("want a positive number of MiB")
	}
	return mib, nil
}

// nest moves the hog into a cgroup with a memory limit at the path names make. A cgroup v2 with
// processes in it can enable no controller for its children, so it leaves its own first.
func nest(names []string) (string, error) {
	write := func(file, data string) error { return os.WriteFile(file, []byte(data), 0o600) }
	pid := strconv.Itoa(os.Getpid())
	if err := os.Mkdir(filepath.Join(cgroupRoot, "hog"), 0o750); err != nil {
		return "", err
	}
	if err := write(filepath.Join(cgroupRoot, "hog", "cgroup.procs"), pid); err != nil {
		return "", err
	}
	dir := cgroupRoot
	for _, name := range names {
		if err := write(filepath.Join(dir, "cgroup.subtree_control"), "+memory"); err != nil {
			return "", err
		}
		dir = filepath.Join(dir, name)
		if err := os.Mkdir(dir, 0o750); err != nil {
			return "", err
		}
	}
	if err := write(filepath.Join(dir, "memory.max"), strconv.Itoa(32<<20)); err != nil {
		return "", err
	}
	// Else a node with swap pages the hog out at its limit and never kills it.
	if err := write(filepath.Join(dir, "memory.swap.max"), "0"); err != nil {
		return "", err
	}
	// The kernel then prints the group it kills whole, as it does for a container.
	if err := write(filepath.Join(dir, "memory.oom.group"), "1"); err != nil {
		return "", err
	}
	return dir, write(filepath.Join(dir, "cgroup.procs"), pid)
}

// state is what the cgroup at dir says of its memory, for a hog its limit did not kill.
func state(dir string) string {
	var b strings.Builder
	for _, f := range []string{"memory.max", "memory.current", "memory.swap.max", "memory.swap.current", "memory.events"} {
		data, err := os.ReadFile(filepath.Join(dir, f))
		if err != nil {
			fmt.Fprintf(&b, "hog: %s: %v\n", f, err)
			continue
		}
		fmt.Fprintf(&b, "hog: %s: %s\n", f, strings.Join(strings.Fields(string(data)), " "))
	}
	return b.String()
}
