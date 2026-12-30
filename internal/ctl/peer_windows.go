package ctl

import "net"

// The process at the other end of a named pipe is not asked for.
func peerPID(net.Conn) int { return 0 }

// ParentPID is the parent of a process, or 0.
func ParentPID(int) int { return 0 }
