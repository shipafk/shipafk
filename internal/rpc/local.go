package rpc

// LocalDevice is what the apps show in place of a device's name for what was done with the
// command line on the server itself.
const LocalDevice = "the terminal"

// Local is a Caller that uses the command line on the server. It has no device.
type Local interface {
	Caller
	Local() bool
}

// IsLocal says whether c uses the command line on the server.
func IsLocal(c Caller) bool {
	l, ok := c.(Local)
	return ok && l.Local()
}
