//go:build ignore

// su_exec is a minimal privilege-dropping exec helper for offline container benchmarks.
package main

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

func main() {
	if len(os.Args) < 3 {
		fmt.Fprintf(os.Stderr, "usage: su-exec uid[:gid] cmd [args...]\n")
		os.Exit(2)
	}
	parts := strings.SplitN(os.Args[1], ":", 2)
	uid, err := strconv.Atoi(parts[0])
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid uid %q: %v\n", parts[0], err)
		os.Exit(2)
	}
	gid := uid
	if len(parts) == 2 {
		gid, err = strconv.Atoi(parts[1])
		if err != nil {
			fmt.Fprintf(os.Stderr, "invalid gid %q: %v\n", parts[1], err)
			os.Exit(2)
		}
	}
	if err := syscall.Setgroups([]int{gid}); err != nil {
		fmt.Fprintf(os.Stderr, "setgroups([%d]): %v\n", gid, err)
		os.Exit(1)
	}
	if err := syscall.Setgid(gid); err != nil {
		fmt.Fprintf(os.Stderr, "setgid(%d): %v\n", gid, err)
		os.Exit(1)
	}
	if err := syscall.Setuid(uid); err != nil {
		fmt.Fprintf(os.Stderr, "setuid(%d): %v\n", uid, err)
		os.Exit(1)
	}
	bin, err := exec.LookPath(os.Args[2])
	if err != nil {
		fmt.Fprintf(os.Stderr, "lookup %s: %v\n", os.Args[2], err)
		os.Exit(127)
	}
	if err := syscall.Exec(bin, os.Args[2:], os.Environ()); err != nil {
		fmt.Fprintf(os.Stderr, "exec %s: %v\n", bin, err)
		os.Exit(126)
	}
}
