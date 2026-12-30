package cli

import "golang.org/x/sys/unix"

const ttyGet, ttySet = unix.TIOCGETA, unix.TIOCSETA
