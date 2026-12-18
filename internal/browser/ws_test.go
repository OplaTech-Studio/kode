package browser_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/browser"
)

func TestWebSocketDialRejectsNonLoopbackAndBadHandshakes(t *testing.T) {
	t.Parallel()

	rejectedTargets := []struct {
		name string
		url  string
	}{
		{"remote domain ws", "ws://example.com:9222/devtools/browser/1"},
		{"remote domain wss", "wss://example.com:9222/devtools/browser/1"},
		{"loopback wss", "wss://127.0.0.1:9222/devtools/browser/1"},
		{"http scheme", "http://127.0.0.1:9222/devtools/browser/1"},
		{"localhost hostname instead of literal", "ws://localhost:9222/devtools/browser/1"},
		{"unspecified 0.0.0.0", "ws://0.0.0.0:9222/devtools/browser/1"},
		{"private RFC1918", "ws://10.0.0.5:9222/devtools/browser/1"},
		{"metadata IP", "ws://169.254.169.254:80/devtools/browser/1"},
		{"127.0.0.2 non-canonical loopback", "ws://127.0.0.2:9222/devtools/browser/1"},
		{"ipv4-mapped ipv6 loopback", "ws://[::ffff:127.0.0.1]:9222/devtools/browser/1"},
		{"missing port", "ws://127.0.0.1/devtools/browser/1"},
		{"embedded credentials", "ws://user:pass@127.0.0.1:9222/devtools/browser/1"},
	}

	for _, tc := range rejectedTargets {
		t.Run("rejects "+tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()

			conn, err := browser.DialWS(ctx, tc.url, browser.WSDialOptions{})
			if err == nil {
				_ = conn.Close()
				t.Fatalf("DialWS(%q) succeeded, expected ErrNonLoopbackWS", tc.url)
			}
			if !errors.Is(err, browser.ErrNonLoopbackWS) {
				t.Fatalf("DialWS(%q) error = %v, want errors.Is ErrNonLoopbackWS", tc.url, err)
			}
		})
	}

	t.Run("rejects invalid Sec-WebSocket-Accept digest", func(t *testing.T) {
		t.Parallel()
		var lc net.ListenConfig
		ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ln.Close() }()

		go func() {
			c, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			defer func() { _ = c.Close() }()
			buf := make([]byte, 1024)
			_, _ = c.Read(buf)
			_, _ = io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: bogus-digest\r\n\r\n")
		}()

		port := ln.Addr().(*net.TCPAddr).Port
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		conn, err := browser.DialWS(ctx, "ws://127.0.0.1:"+strconv.Itoa(port)+"/devtools", browser.WSDialOptions{})
		if err == nil {
			_ = conn.Close()
			t.Fatal("expected bad Sec-WebSocket-Accept handshake to fail")
		}
	})
}

func TestWebSocketFramingMaskingFragmentationPingPongAndCaps(t *testing.T) {
	t.Parallel()

	t.Run("masks client frames across payload length classes and reassembles fragmented frames with interleaved ping", func(t *testing.T) {
		t.Parallel()
		var lc net.ListenConfig
		ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ln.Close() }()

		serverErrCh := make(chan error, 1)
		pongCh := make(chan string, 1)

		smallMsg := []byte("hello-cdp")
		medMsg := bytes.Repeat([]byte("m"), 30000)
		largeMsg := bytes.Repeat([]byte("L"), 70000)

		go func() {
			c, aErr := ln.Accept()
			if aErr != nil {
				serverErrCh <- aErr
				return
			}
			defer func() { _ = c.Close() }()
			br, hErr := acceptTestWS(c)
			if hErr != nil {
				serverErrCh <- hErr
				return
			}

			for _, want := range [][]byte{smallMsg, medMsg, largeMsg} {
				fr, rErr := readClientFrame(br)
				if rErr != nil {
					serverErrCh <- rErr
					return
				}
				if !fr.masked {
					serverErrCh <- errors.New("client frame was not masked")
					return
				}
				if !fr.fin || !bytes.Equal(fr.payload, want) {
					serverErrCh <- errors.New("client frame payload mismatch")
					return
				}
			}

			// Send a 3-part fragmented text message with an interleaved Ping frame.
			if err := writeServerFrame(c, false, 0, 0x1, []byte("part-one:")); err != nil {
				serverErrCh <- err
				return
			}
			if err := writeServerFrame(c, true, 0, 0x9, []byte("heartbeat-42")); err != nil {
				serverErrCh <- err
				return
			}
			if err := writeServerFrame(c, false, 0, 0x0, []byte("part-two:")); err != nil {
				serverErrCh <- err
				return
			}
			if err := writeServerFrame(c, true, 0, 0x0, []byte("part-three")); err != nil {
				serverErrCh <- err
				return
			}

			// Read the auto-pong sent by client.
			fr, rErr := readClientFrame(br)
			if rErr != nil {
				serverErrCh <- rErr
				return
			}
			if !fr.masked || fr.opcode != 0xA {
				serverErrCh <- errors.New("expected masked pong frame from client")
				return
			}
			pongCh <- string(fr.payload)
			serverErrCh <- nil
		}()

		port := ln.Addr().(*net.TCPAddr).Port
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		ws, err := browser.DialWS(ctx, "ws://127.0.0.1:"+strconv.Itoa(port)+"/devtools/browser/test", browser.WSDialOptions{})
		if err != nil {
			t.Fatalf("DialWS: %v", err)
		}
		defer func() { _ = ws.Close() }()

		for _, msg := range [][]byte{smallMsg, medMsg} {
			if err := ws.WriteText(ctx, msg); err != nil {
				t.Fatalf("WriteText(%d): %v", len(msg), err)
			}
		}
		if err := ws.WriteBinary(ctx, largeMsg); err != nil {
			t.Fatalf("WriteBinary(%d): %v", len(largeMsg), err)
		}

		op, payload, err := ws.ReadMessage(ctx)
		if err != nil {
			t.Fatalf("ReadMessage: %v", err)
		}
		if op != browser.OpcodeText || string(payload) != "part-one:part-two:part-three" {
			t.Fatalf("reassembled = (%d, %q), want (OpcodeText, %q)", op, string(payload), "part-one:part-two:part-three")
		}

		if gotPong := <-pongCh; gotPong != "heartbeat-42" {
			t.Fatalf("auto-pong payload = %q, want heartbeat-42", gotPong)
		}
		if sErr := <-serverErrCh; sErr != nil {
			t.Fatalf("server validation: %v", sErr)
		}
	})

	t.Run("rejects oversized 64-bit frame header before allocating memory", func(t *testing.T) {
		t.Parallel()
		var lc net.ListenConfig
		ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ln.Close() }()

		go func() {
			c, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			defer func() { _ = c.Close() }()
			if _, hErr := acceptTestWS(c); hErr != nil {
				return
			}
			// Claim a 1 TiB frame without sending payload bytes; a naive
			// implementation that allocates make([]byte, length) first crashes/OOMs.
			var hdr [10]byte
			hdr[0] = 0x81 // FIN + Text
			hdr[1] = 127
			binary.BigEndian.PutUint64(hdr[2:], 1<<40)
			_, _ = c.Write(hdr[:])
		}()

		port := ln.Addr().(*net.TCPAddr).Port
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		ws, err := browser.DialWS(ctx, "ws://127.0.0.1:"+strconv.Itoa(port)+"/devtools", browser.WSDialOptions{
			MaxMessageBytes: 1024,
		})
		if err != nil {
			t.Fatalf("DialWS: %v", err)
		}
		defer func() { _ = ws.Close() }()

		_, _, err = ws.ReadMessage(ctx)
		if !errors.Is(err, browser.ErrWSMessageTooLarge) {
			t.Fatalf("ReadMessage error = %v, want ErrWSMessageTooLarge", err)
		}
	})

	t.Run("rejects fragmented message whose combined size exceeds limit", func(t *testing.T) {
		t.Parallel()
		var lc net.ListenConfig
		ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ln.Close() }()

		go func() {
			c, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			defer func() { _ = c.Close() }()
			if _, hErr := acceptTestWS(c); hErr != nil {
				return
			}
			_ = writeServerFrame(c, false, 0, 0x1, bytes.Repeat([]byte("a"), 700))
			_ = writeServerFrame(c, true, 0, 0x0, bytes.Repeat([]byte("b"), 700))
		}()

		port := ln.Addr().(*net.TCPAddr).Port
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		ws, err := browser.DialWS(ctx, "ws://127.0.0.1:"+strconv.Itoa(port)+"/devtools", browser.WSDialOptions{
			MaxMessageBytes: 1024,
		})
		if err != nil {
			t.Fatalf("DialWS: %v", err)
		}
		defer func() { _ = ws.Close() }()

		_, _, err = ws.ReadMessage(ctx)
		if !errors.Is(err, browser.ErrWSMessageTooLarge) {
			t.Fatalf("ReadMessage error = %v, want ErrWSMessageTooLarge", err)
		}
	})

	t.Run("respects context cancellation during blocked read", func(t *testing.T) {
		t.Parallel()
		var lc net.ListenConfig
		ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ln.Close() }()

		hold := make(chan struct{})
		defer close(hold)
		go func() {
			c, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			defer func() { _ = c.Close() }()
			if _, hErr := acceptTestWS(c); hErr != nil {
				return
			}
			<-hold
		}()

		port := ln.Addr().(*net.TCPAddr).Port
		dialCtx, dialCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer dialCancel()

		ws, err := browser.DialWS(dialCtx, "ws://127.0.0.1:"+strconv.Itoa(port)+"/devtools", browser.WSDialOptions{})
		if err != nil {
			t.Fatalf("DialWS: %v", err)
		}
		defer func() { _ = ws.Close() }()

		readCtx, readCancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		defer readCancel()
		_, _, err = ws.ReadMessage(readCtx)
		if err == nil || (!errors.Is(err, context.DeadlineExceeded) && !strings.Contains(err.Error(), "deadline")) {
			t.Fatalf("ReadMessage on expired ctx = %v, want context.DeadlineExceeded", err)
		}
	})
}
