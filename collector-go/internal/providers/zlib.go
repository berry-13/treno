package providers

import (
	"bytes"
	"compress/zlib"
	"io"
)

func newZlib(b []byte) (io.Reader, error) { return zlib.NewReader(bytes.NewReader(b)) }
