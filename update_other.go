//go:build !linux && !darwin

package main

import "os/exec"

// Elsewhere git runs as this process does.
func asOwner(*exec.Cmd, string) {}
