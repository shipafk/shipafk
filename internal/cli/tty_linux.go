package cli

import "golang.org/x/sys/unix"

const ttyGet, ttySet = unix.TCGETS, unix.TCSETS
