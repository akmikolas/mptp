package protocol

import (
	"crypto/rand"
	"io"
)

var cryptoRandReader io.Reader = rand.Reader
