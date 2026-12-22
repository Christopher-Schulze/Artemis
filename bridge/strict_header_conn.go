package bridge

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"unicode/utf8"
)

// strictHeaderCap bounds the raw header block a client may send to the
// Chromium policy proxy before policy evaluation (strict CRLF-only, UTF-8,
// header-cap byte contract). It matches the shared egress canonical wire
// header cap.
const strictHeaderCap = 64 << 10

var errStrictHeader = errors.New("policy proxy: strict header contract violated")

// strictHeaderListener wraps every accepted connection in a
// strictHeaderConn so the byte contract is enforced on the raw stream
// before Go's HTTP parser (and therefore before any policy evaluation or
// upstream byte) sees the request.
type strictHeaderListener struct {
	net.Listener
}

func (listener strictHeaderListener) Accept() (net.Conn, error) {
	conn, err := listener.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &strictHeaderConn{Conn: conn}, nil
}

// strictHeaderConn sniffs the first header block of a connection, which is the
// only one because the proxy server closes after one request: it reads
// until the CRLF terminator (bounded by strictHeaderCap), validates the
// block (CRLF-only line endings, valid UTF-8, no control bytes, cap), and
// only then replays the buffered bytes to the HTTP parser. Body and
// tunneled bytes after the terminator pass through untouched.
type strictHeaderConn struct {
	net.Conn
	checked  bool
	buffered []byte
}

func (conn *strictHeaderConn) Read(target []byte) (int, error) {
	if !conn.checked {
		conn.checked = true
		if err := conn.sniffHeaderBlock(); err != nil {
			return 0, err
		}
	}
	if len(conn.buffered) > 0 {
		copied := copy(target, conn.buffered)
		conn.buffered = conn.buffered[copied:]
		return copied, nil
	}
	return conn.Conn.Read(target)
}

func (conn *strictHeaderConn) sniffHeaderBlock() error {
	var buf []byte
	chunk := make([]byte, 4096)
	for {
		if idx := bytes.Index(buf, []byte("\r\n\r\n")); idx >= 0 {
			if err := validateStrictHeaderBlock(buf[:idx+4]); err != nil {
				return err
			}
			conn.buffered = buf
			return nil
		}
		if len(buf) > strictHeaderCap {
			return fmt.Errorf("%w: header block exceeds %d bytes", errStrictHeader, strictHeaderCap)
		}
		if hasBareLF(buf) {
			return fmt.Errorf("%w: bare LF line ending", errStrictHeader)
		}
		read, err := conn.Conn.Read(chunk)
		if read > 0 {
			buf = append(buf, chunk[:read]...)
		}
		if err != nil {
			if len(buf) == 0 {
				return err
			}
			if errors.Is(err, io.EOF) {
				return fmt.Errorf("%w: incomplete header block", errStrictHeader)
			}
			return err
		}
	}
}

func hasBareLF(buf []byte) bool {
	for i, b := range buf {
		if b == '\n' && (i == 0 || buf[i-1] != '\r') {
			return true
		}
	}
	return false
}

// validateStrictHeaderBlock enforces the wire byte contract on one complete
// header block (request line plus headers, CRLF terminated): valid UTF-8,
// CRLF-only line endings and no control bytes other than tab/CRLF.
func validateStrictHeaderBlock(head []byte) error {
	if len(head) > strictHeaderCap {
		return fmt.Errorf("%w: header block exceeds %d bytes", errStrictHeader, strictHeaderCap)
	}
	if !utf8.Valid(head) {
		return fmt.Errorf("%w: invalid UTF-8 in header block", errStrictHeader)
	}
	if hasBareLF(head) {
		return fmt.Errorf("%w: bare LF line ending", errStrictHeader)
	}
	for _, b := range head {
		if (b < 0x20 && b != '\r' && b != '\n' && b != '\t') || b == 0x7f {
			return fmt.Errorf("%w: control byte in header block", errStrictHeader)
		}
	}
	return nil
}
