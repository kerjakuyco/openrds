//go:build linux || darwin

package main

import (
	"os"
	"os/exec"
	"syscall"
)

// Run the command as the owner of dir when that is someone else and this
// process may switch, as root in the console's container may.
func asOwner(cmd *exec.Cmd, dir string) {
	if os.Geteuid() != 0 {
		return
	}
	info, err := os.Stat(dir)
	if err != nil {
		return
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Uid == 0 {
		return
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: st.Uid, Gid: st.Gid}}
}
