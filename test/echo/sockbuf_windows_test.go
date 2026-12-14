//go:build integration && windows

package echo_test

import "golang.org/x/sys/windows"

func setBufs(fd uintptr) error {
	if err := windows.SetsockoptInt(windows.Handle(fd), windows.SOL_SOCKET, windows.SO_RCVBUF, sockBuf); err != nil {
		return err
	}
	return windows.SetsockoptInt(windows.Handle(fd), windows.SOL_SOCKET, windows.SO_SNDBUF, sockBuf)
}

func getBufs(fd uintptr) (rcv, snd int, err error) {
	if rcv, err = windows.GetsockoptInt(windows.Handle(fd), windows.SOL_SOCKET, windows.SO_RCVBUF); err != nil {
		return 0, 0, err
	}
	snd, err = windows.GetsockoptInt(windows.Handle(fd), windows.SOL_SOCKET, windows.SO_SNDBUF)
	return rcv, snd, err
}
