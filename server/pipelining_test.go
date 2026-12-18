package server

import (
	"bufio"
	"net"
	"strings"
	"testing"
	"time"
)

// helper: create in-memory connection pair
func connPair() (c1, c2 net.Conn) {
	c1, c2 = net.Pipe()
	return
}

// readReply reads one reply line with a deadline so a missing reply fails
// the test instead of hanging it (regression: pipelined replies used to be
// buffered until the next command arrived in a new read).
func readReply(t *testing.T, client net.Conn, r *bufio.Reader) string {
	t.Helper()
	if err := client.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("setting read deadline: %v", err)
	}
	defer func() { _ = client.SetReadDeadline(time.Time{}) }()

	line, err := readLine(r)
	if err != nil {
		t.Fatalf("timed out waiting for reply: %v", err)
	}
	return line
}

func readLine(r *bufio.Reader) (string, error) {
	var sb strings.Builder
	for {
		b, err := r.ReadByte()
		if err != nil {
			return "", err
		}
		sb.WriteByte(b)
		if b == '\n' {
			return strings.TrimRight(sb.String(), "\r\n"), nil
		}
	}
}

// expectReply asserts the next reply line has the given prefix.
func expectReply(t *testing.T, client net.Conn, r *bufio.Reader, want string) {
	t.Helper()
	got := readReply(t, client, r)
	if !strings.HasPrefix(got, want) {
		t.Fatalf("expected reply prefix %q, got %q (reply never sent?)", want, got)
	}
}

// readBanner reads the 220 greeting.
func readBanner(t *testing.T, client net.Conn, r *bufio.Reader) {
	t.Helper()
	greet := readReply(t, client, r)
	if !strings.HasPrefix(greet, "220") {
		t.Fatalf("expected 220 greeting, got %q", greet)
	}
}

// readEhlo sends EHLO and consumes the whole multiline reply.
func readEhlo(t *testing.T, client net.Conn, r *bufio.Reader) {
	t.Helper()
	_, _ = client.Write([]byte("EHLO example.com\r\n"))
	for {
		line := readReply(t, client, r)
		if strings.HasPrefix(line, "250 ") {
			break
		}
		if !strings.HasPrefix(line, "250-") {
			t.Fatalf("unexpected EHLO reply line %q", line)
		}
	}
}

// TestPipelinedCommandsGetImmediateReplies reproduces the behaviour matrix
// from BADSMTP-PIPELINING-BUG.md: two or more complete commands in one TCP
// read used to produce zero reply bytes until a later command arrived.
// Each case consumes a prelude, sends the batch in a single Write — as
// PIPELINING clients do — then expects every reply immediately, in order,
// without sending any further input.
func TestPipelinedCommandsGetImmediateReplies(t *testing.T) {
	tests := []struct {
		name    string
		prelude func(t *testing.T, client net.Conn, r *bufio.Reader)
		batch   string
		consume func(t *testing.T, client net.Conn, r *bufio.Reader)
	}{
		{
			name:    "MAIL and RCPT in one write",
			prelude: func(t *testing.T, client net.Conn, r *bufio.Reader) { readEhlo(t, client, r) },
			batch:   "MAIL FROM:<a@b.c>\r\nRCPT TO:<x@example.com>\r\n",
			consume: func(t *testing.T, client net.Conn, r *bufio.Reader) {
				expectReply(t, client, r, "250") // MAIL
				expectReply(t, client, r, "250") // RCPT
			},
		},
		{
			name: "two RCPTs in one write (the msmtp case)",
			prelude: func(t *testing.T, client net.Conn, r *bufio.Reader) {
				readEhlo(t, client, r)
				_, _ = client.Write([]byte("MAIL FROM:<a@b.c>\r\n"))
				expectReply(t, client, r, "250")
			},
			batch: "RCPT TO:<x@example.com>\r\nRCPT TO:<y@example.com>\r\n",
			consume: func(t *testing.T, client net.Conn, r *bufio.Reader) {
				expectReply(t, client, r, "250") // RCPT 1
				expectReply(t, client, r, "250") // RCPT 2
			},
		},
		{
			name:    "EHLO and MAIL in one write",
			prelude: func(t *testing.T, client net.Conn, r *bufio.Reader) {},
			batch:   "EHLO t.example\r\nMAIL FROM:<a@b.c>\r\n",
			consume: func(t *testing.T, client net.Conn, r *bufio.Reader) {
				// Consume the EHLO multiline reply already sent with the batch
				for {
					line := readReply(t, client, r)
					if strings.HasPrefix(line, "250 ") {
						break
					}
					if !strings.HasPrefix(line, "250-") {
						t.Fatalf("unexpected EHLO reply line %q", line)
					}
				}
				expectReply(t, client, r, "250") // MAIL
			},
		},
		{
			name:    "MAIL and RSET in one write",
			prelude: func(t *testing.T, client net.Conn, r *bufio.Reader) { readEhlo(t, client, r) },
			batch:   "MAIL FROM:<a@b.c>\r\nRSET\r\n",
			consume: func(t *testing.T, client net.Conn, r *bufio.Reader) {
				expectReply(t, client, r, "250") // MAIL
				expectReply(t, client, r, "250") // RSET
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, serverConn := connPair()
			defer func() {
				_ = client.Close()
				_ = serverConn.Close()
			}()

			cfg := &Config{Port: 2525, MessageStore: NewDiscardMessageStore()}
			sess := NewSession(serverConn, cfg, nil)
			go func() { _ = sess.Handle() }()

			r := bufio.NewReader(client)
			readBanner(t, client, r)
			tt.prelude(t, client, r)

			// Send the whole batch in a single Write, as PIPELINING clients
			// do (msmtp sends MAIL + all RCPTs in one segment). net.Pipe is
			// synchronous, so a batch larger than one command can deadlock
			// against the server's interleaved writes; write in a goroutine.
			go func() {
				_, _ = client.Write([]byte(tt.batch))
			}()

			// No further input is sent: every reply must arrive without it.
			tt.consume(t, client, r)
		})
	}
}

// TestPipelinedMailRcptThenData checks the full pipelined transaction from
// the report: MAIL + RCPT in one segment, then DATA in a new segment, must
// return 250/250/354 and a final 250 for the message, and the session must
// stay usable afterwards.
func TestPipelinedMailRcptThenData(t *testing.T) {
	client, serverConn := connPair()
	defer func() {
		_ = client.Close()
		_ = serverConn.Close()
	}()

	cfg := &Config{Port: 2525, MessageStore: NewDiscardMessageStore()}
	sess := NewSession(serverConn, cfg, nil)
	go func() { _ = sess.Handle() }()

	r := bufio.NewReader(client)
	readBanner(t, client, r)
	readEhlo(t, client, r)

	// One segment: MAIL + RCPT. net.Pipe is synchronous, so write from a
	// goroutine to avoid deadlocking against the server's interleaved writes.
	go func() {
		_, _ = client.Write([]byte("MAIL FROM:<a@b.c>\r\nRCPT TO:<x@example.com>\r\n"))
	}()
	expectReply(t, client, r, "250") // MAIL
	expectReply(t, client, r, "250") // RCPT

	// New segment: DATA, message body, then final 250
	_, _ = client.Write([]byte("DATA\r\n"))
	expectReply(t, client, r, "354")
	_, _ = client.Write([]byte("Subject: hi\r\n\r\nbody\r\n.\r\n"))
	expectReply(t, client, r, "250")

	// Session stays usable afterwards
	_, _ = client.Write([]byte("NOOP\r\n"))
	expectReply(t, client, r, "250")
}

// TestPipelinedNoopQuit keeps the behaviour documented by the old test:
// NOOPs pipelined with QUIT must all be answered in order.
func TestPipelinedNoopQuit(t *testing.T) {
	client, serverConn := connPair()
	defer func() {
		_ = client.Close()
		_ = serverConn.Close()
	}()

	cfg := &Config{Port: 2525}
	sess := NewSession(serverConn, cfg, nil)
	go func() { _ = sess.Handle() }()

	r := bufio.NewReader(client)
	readBanner(t, client, r)
	readEhlo(t, client, r)

	_, _ = client.Write([]byte("NOOP\r\nNOOP\r\nQUIT\r\n"))
	for _, want := range []string{"250", "250", "221"} {
		expectReply(t, client, r, want)
	}
}
