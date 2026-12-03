//go:build !unix

package main

import "os/exec"

func detachControllingTTY(_ *exec.Cmd) {}
