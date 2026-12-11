package bridge

import (
	"net"
	"strings"
	"testing"
	"time"
)

// strictBridgePair wires a client to a strictHeaderConn over a real local
// TCP pair so the sniffing reader observes the same chunking as production.
func strictBridgePair(t *testing.T, payload []byte) net.Conn {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	type accepted struct {
		conn net.Conn
		err  error
	}
	acceptedCh := make(chan accepted, 1)
	go func() {
		conn, err := listener.Accept()
		acceptedCh <- accepted{conn, err}
	}()
	client, err := net.Dial("tcp4", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	result := <-acceptedCh
	if result.err != nil {
		t.Fatal(result.err)
	}
	server := &strictHeaderConn{Conn: result.conn}
	t.Cleanup(func() { _ = server.Close() })
	if _, err := client.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := server.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	return server
}

func readStrict(t *testing.T, conn net.Conn, want int) ([]byte, error) {
	t.Helper()
	buf := make([]byte, 0, want)
	tmp := make([]byte, 4096)
	for len(buf) < want {
		n, err := conn.Read(tmp)
		buf = append(buf, tmp[:n]...)
		if err != nil {
			return buf, err
		}
	}
	return buf, nil
}

// TestStrictHeaderConnContract proves the raw byte contract: bare LF,
// invalid UTF-8 and oversized header blocks are rejected before any byte
// reaches the HTTP parser, while a CRLF block with a bare-LF body passes
// byte for byte.
func TestStrictHeaderConnContract(t *testing.T) {
	valid := "GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\nContent-Length: 4\r\n\r\nbody"
	conn := strictBridgePair(t, []byte(valid))
	got, err := readStrict(t, conn, len(valid))
	if err != nil {
		t.Fatalf("valid CRLF block must pass: %v", err)
	}
	if string(got) != valid {
		t.Fatalf("bytes altered: got %q want %q", got, valid)
	}

	bareLF := "GET http://example.com/ HTTP/1.1\nHost: example.com\n\n"
	conn = strictBridgePair(t, []byte(bareLF))
	if _, err := conn.Read(make([]byte, 64)); err == nil || !strings.Contains(err.Error(), "bare LF") {
		t.Fatalf("bare LF must be rejected, got err=%v", err)
	}

	invalidUTF8 := "GET http://example.com/ HTTP/1.1\r\nX-Test: \xff\xfe\r\n\r\n"
	conn = strictBridgePair(t, []byte(invalidUTF8))
	if _, err := conn.Read(make([]byte, 64)); err == nil || !strings.Contains(err.Error(), "invalid UTF-8") {
		t.Fatalf("invalid UTF-8 must be rejected, got err=%v", err)
	}

	oversized := "GET http://example.com/ HTTP/1.1\r\nX-Pad: " + strings.Repeat("a", strictHeaderCap) + "\r\n\r\n"
	conn = strictBridgePair(t, []byte(oversized))
	if _, err := conn.Read(make([]byte, 64)); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("oversized header block must be rejected, got err=%v", err)
	}
}

func TestStrictHeaderConnIncompleteBlockRejected(t *testing.T) {
	// A client that half-closes mid-block yields an incomplete-block
	// rejection rather than a partial-header parse.
	raw := []byte("GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\n")
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	done := make(chan error, 1)
	go func() {
		serverConn, err := listener.Accept()
		if err != nil {
			done <- err
			return
		}
		defer func() { _ = serverConn.Close() }()
		strict := &strictHeaderConn{Conn: serverConn}
		_ = strict.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, err = strict.Read(make([]byte, 4096))
		done <- err
	}()
	client, err := net.Dial("tcp4", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	if _, err := client.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := client.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil || !strings.Contains(err.Error(), "incomplete") {
		t.Fatalf("half-closed incomplete block must be rejected, got %v", err)
	}
}
