package protocol

import "net"

// SetNoDelay turns Nagle's algorithm off on a connection.
//
// Nagle holds a small write back until the previous one is acknowledged. On
// a link with a round-trip time worth measuring, that turns every small
// message into a round trip of its own: the message waits for the
// acknowledgement of the one before it.
//
// The frames mptp sends are small and frequent, so this is exactly the case
// where the delay is worth avoiding. The connection is a TCP one in every
// case that matters; anything else is left alone.
func SetNoDelay(conn net.Conn) {
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.SetNoDelay(true)
	}
}
