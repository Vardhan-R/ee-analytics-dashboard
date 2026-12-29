//go:build !unix

package gitx

import "os/exec"

// killGroupOnCancel relies on exec.CommandContext killing the git process
// itself; process groups are only managed on Unix.
func killGroupOnCancel(*exec.Cmd) {}
