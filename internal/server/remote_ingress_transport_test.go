package server

import (
	"bufio"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Spec 145 FR-005a on real connections: a refused remote request is answered
// promptly without reading its body, the connection is closed after a
// bounded lingering close, and classification is per request on a reused
// connection. HTTP/2 :authority and Host are both checked.

func startRigServer(t *testing.T, rig *remoteTestRig) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(rig.h)
	srv.Config.DisableGeneralOptionsHandler = true
	srv.Config.ReadHeaderTimeout = 10 * time.Second
	srv.Start()
	t.Cleanup(srv.Close)
	return srv
}

func dialRaw(t *testing.T, srv *httptest.Server) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp", srv.Listener.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// A refused remote upload: the response arrives before the body is sent, the
// server never asks for the body (no 100 Continue), and the connection is
// closed within the linger bound even though the client keeps sending.
func TestRemoteTransport_RefusalIsPromptAndBounded(t *testing.T) {
	rig := newRemoteTestRig(t, remoteOnConfig())
	srv := startRigServer(t, rig)
	for _, hdr := range []string{
		"Content-Length: 104857600\r\n",
		"Transfer-Encoding: chunked\r\n",
		"Content-Length: 104857600\r\nExpect: 100-continue\r\n",
	} {
		t.Run(strings.TrimSpace(hdr), func(t *testing.T) {
			c := dialRaw(t, srv)
			_ = c.SetDeadline(time.Now().Add(10 * time.Second))
			start := time.Now()
			_, err := io.WriteString(c, "POST /api/v1/servers HTTP/1.1\r\nHost: mcp.example.com\r\n"+hdr+"\r\n")
			require.NoError(t, err)
			// Keep uploading slowly in the background; record when the
			// server stops accepting bytes (it closed the connection).
			writeFailed := make(chan time.Duration, 1)
			go func() {
				chunk := []byte(strings.Repeat("x", 1024))
				for {
					time.Sleep(20 * time.Millisecond)
					if _, err := c.Write(chunk); err != nil {
						writeFailed <- time.Since(start)
						return
					}
				}
			}()
			br := bufio.NewReader(c)
			line, err := br.ReadString('\n')
			require.NoError(t, err)
			assert.True(t, strings.HasPrefix(line, "HTTP/1.1 404"), "got %q", line)
			assert.Less(t, time.Since(start), 500*time.Millisecond, "the refusal must not wait for the body")
			resp, err := http.ReadResponse(bufio.NewReader(io.MultiReader(strings.NewReader(line), br)), nil)
			require.NoError(t, err)
			assert.True(t, resp.Close, "Connection: close")
			_, _ = io.Copy(io.Discard, resp.Body)
			select {
			case after := <-writeFailed:
				// Lingering close: the server drains for about remoteLinger,
				// then closes; never unbounded.
				assert.Greater(t, after, remoteLinger/2, "the server must linger before closing")
				assert.Less(t, after, remoteLinger+1500*time.Millisecond, "the linger is time-bounded")
			case <-time.After(5 * time.Second):
				t.Fatal("the server never closed a refused upload")
			}
			assert.Zero(t, rig.bodyRd.Load(), "no handler read the body")
			assert.Zero(t, rig.local.Load())
		})
	}
}

// Classification is per request on a reused connection: a local request
// keeps the connection, the remote one after it is refused and closes it.
func TestRemoteTransport_PerRequestOnReusedConnection(t *testing.T) {
	rig := newRemoteTestRig(t, remoteOnConfig())
	srv := startRigServer(t, rig)
	c := dialRaw(t, srv)
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	br := bufio.NewReader(c)
	host := srv.Listener.Addr().String()

	_, err := io.WriteString(c, "GET /mcp HTTP/1.1\r\nHost: "+host+"\r\n\r\n")
	require.NoError(t, err)
	resp, err := http.ReadResponse(br, nil)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	_, err = io.WriteString(c, "GET /mcp HTTP/1.1\r\nHost: "+host+"\r\nCF-Ray: 1\r\n\r\n")
	require.NoError(t, err)
	resp, err = http.ReadResponse(br, nil)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	require.Equal(t, http.StatusNotFound, resp.StatusCode)

	_, _ = io.WriteString(c, "GET /mcp HTTP/1.1\r\nHost: "+host+"\r\n\r\n")
	_, err = http.ReadResponse(br, nil)
	require.Error(t, err, "the connection is closed after a refusal")
	assert.EqualValues(t, 1, rig.local.Load())
}

// HTTP/1 parser-level cases: what net/http rejects never reaches the choke
// point; what it accepts is classified.
func TestRemoteTransport_HTTP1Targets(t *testing.T) {
	rig := newRemoteTestRig(t, remoteOnConfig())
	srv := startRigServer(t, rig)
	host := srv.Listener.Addr().String()
	cases := []struct {
		req  string
		want int
	}{
		{"GET http://" + host + "/mcp HTTP/1.1\r\nHost: " + host + "\r\n\r\n", 404},                 // absolute form
		{"GET http://evil.example/mcp HTTP/1.1\r\nHost: " + host + "\r\n\r\n", 404},                 // absolute form, other authority
		{"CONNECT " + host + " HTTP/1.1\r\nHost: " + host + "\r\n\r\n", 404},                        // authority form
		{"OPTIONS * HTTP/1.1\r\nHost: " + host + "\r\n\r\n", 404},                                   // asterisk form
		{"GET /mcp HTTP/1.1\r\nHost: localhost.\r\n\r\n", 404},                                      // trailing dot
		{"GET /mcp HTTP/1.1\r\nHost: user@localhost\r\n\r\n", 400},                                  // net/http refuses
		{"GET /mcp HTTP/1.1\r\nHost: [::ffff:127.0.0.1]\r\n\r\n", 404},                              // mapped
		{"GET /mcp HTTP/1.1\r\nHost: 127.1\r\n\r\n", 404},                                           // short IPv4
		{"GET /mcp HTTP/1.1\r\nHost: localhost\r\nHost: localhost\r\n\r\n", 400},                    // duplicate Host: refused by net/http
		{"GET /mcp HTTP/1.0\r\n\r\n", 404},                                                          // no Host on TCP
		{"GET /mcp HTTP/1.1\r\nHost: " + host + "\r\nX-FORWARDED-FOR: 1\r\n\r\n", 404},              // upper case
		{"GET /mcp HTTP/1.1\r\nHost: " + host + "\r\nx_forwarded_for: 1\r\n\r\n", 404},              // underscore spelling
		{"GET /mcp HTTP/1.1\r\nHost: " + host + "\r\nCf-Connecting-Ip:\r\n\r\n", 404},               // empty value
		{"GET /mcp HTTP/1.1\r\nHost: " + host + "\r\nConnection: CF-Ray\r\nCF-Ray: 1\r\n\r\n", 404}, // hop-by-hop nomination
		{"GET /mcp HTTP/1.1\r\nHost: " + host + "\r\n\r\n", 200},                                    // local
		{"GET /mcp HTTP/1.1\r\nHost: LOCALHOST:" + strings.Split(host, ":")[1] + "\r\n\r\n", 200},
	}
	for _, tc := range cases {
		c := dialRaw(t, srv)
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		_, err := io.WriteString(c, tc.req)
		require.NoError(t, err)
		method := strings.SplitN(tc.req, " ", 2)[0]
		resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: method})
		require.NoError(t, err, tc.req)
		_ = resp.Body.Close()
		assert.Equal(t, tc.want, resp.StatusCode, "%q", tc.req)
		_ = c.Close()
	}
	assert.EqualValues(t, 2, rig.local.Load(), "only the two local requests reached the chain")
}

// --- HTTP/2 --------------------------------------------------------------------------

// h2Request sends one HTTP/2 request with the given header fields (in order,
// pseudo-headers first) over TLS and returns the response status (200 or 404,
// the two statuses the test needs; anything else is an error).
func h2Request(t *testing.T, addr string, fields [][2]string) (int, error) {
	t.Helper()
	conn, err := tls.Dial("tcp", addr, &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h2"}}) //nolint:gosec // test server certificate
	require.NoError(t, err)
	defer conn.Close()
	require.Equal(t, "h2", conn.ConnectionState().NegotiatedProtocol)
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	_, err = io.WriteString(conn, "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n")
	require.NoError(t, err)
	writeFrame := func(typ, flags byte, stream uint32, payload []byte) {
		hdr := make([]byte, 9)
		hdr[0], hdr[1], hdr[2] = byte(len(payload)>>16), byte(len(payload)>>8), byte(len(payload))
		hdr[3], hdr[4] = typ, flags
		binary.BigEndian.PutUint32(hdr[5:], stream)
		_, err := conn.Write(append(hdr, payload...))
		require.NoError(t, err)
	}
	writeFrame(0x4, 0, 0, nil) // SETTINGS
	var block []byte
	for _, f := range fields {
		block = append(block, 0x00) // literal without indexing, new name
		block = append(block, byte(len(f[0])))
		block = append(block, f[0]...)
		block = append(block, byte(len(f[1])))
		block = append(block, f[1]...)
	}
	writeFrame(0x1, 0x1|0x4, 1, block) // HEADERS, END_STREAM|END_HEADERS
	br := bufio.NewReader(conn)
	for {
		hdr := make([]byte, 9)
		if _, err := io.ReadFull(br, hdr); err != nil {
			return 0, err
		}
		n := int(hdr[0])<<16 | int(hdr[1])<<8 | int(hdr[2])
		payload := make([]byte, n)
		if _, err := io.ReadFull(br, payload); err != nil {
			return 0, err
		}
		typ, flags, stream := hdr[3], hdr[4], binary.BigEndian.Uint32(hdr[5:])&0x7fffffff
		switch {
		case typ == 0x4 && flags&0x1 == 0:
			writeFrame(0x4, 0x1, 0, nil) // ACK the server's SETTINGS
		case typ == 0x3 && stream == 1: // RST_STREAM before any response
			return 0, errors.New("stream reset")
		case typ == 0x7: // GOAWAY
			return 0, fmt.Errorf("goaway %x", payload)
		case typ == 0x1 && stream == 1:
			if flags&0x8 != 0 { // PADDED
				payload = payload[1:]
			}
			if flags&0x20 != 0 { // PRIORITY
				payload = payload[5:]
			}
			switch payload[0] {
			case 0x88:
				return 200, nil
			case 0x8d:
				return 404, nil
			}
			return 0, fmt.Errorf("unexpected status encoding %x", payload[0])
		}
	}
}

func TestRemoteTransport_HTTP2Authorities(t *testing.T) {
	rig := newRemoteTestRig(t, remoteOnConfig())
	srv := httptest.NewUnstartedServer(rig.h)
	srv.EnableHTTP2 = true
	srv.Config.DisableGeneralOptionsHandler = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	addr := srv.Listener.Addr().String()
	port := strings.Split(addr, ":")[1]
	get := func(extra ...[2]string) [][2]string {
		f := [][2]string{{":method", "GET"}, {":scheme", "https"}, {":path", "/mcp"}}
		return append(f, extra...)
	}
	cases := []struct {
		name   string
		fields [][2]string
		want   int
	}{
		{"local authority", get([2]string{":authority", "localhost:" + port}), 200},
		{"public authority", get([2]string{":authority", "mcp.example.com"}), 404},
		{"host differs from authority", get([2]string{":authority", "localhost:" + port}, [2]string{"host", "mcp.example.com"}), 404},
		{"host same as authority", get([2]string{":authority", "localhost:" + port}, [2]string{"host", "localhost:" + port}), 200},
		{"host only, local", get([2]string{"host", "localhost:" + port}), 200},
		{"host only, public", get([2]string{"host", "mcp.example.com"}), 404},
		{"cf-ray", get([2]string{":authority", "localhost:" + port}, [2]string{"cf-ray", "1"}), 404},
		{"x-forwarded-for", get([2]string{":authority", "127.0.0.1:" + port}, [2]string{"x-forwarded-for", "1.2.3.4"}), 404},
		{"options star", [][2]string{{":method", "OPTIONS"}, {":scheme", "https"}, {":path", "*"}, {":authority", "localhost:" + port}}, 404},
	}
	for _, tc := range cases {
		got, err := h2Request(t, addr, tc.fields)
		if tc.want == 404 && err != nil {
			continue // a protocol-level refusal by net/http is also a refusal
		}
		require.NoError(t, err, tc.name)
		assert.Equal(t, tc.want, got, tc.name)
	}
	// CONNECT (authority form) is refused at the protocol level or classified remote.
	got, err := h2Request(t, addr, [][2]string{{":method", "CONNECT"}, {":authority", "localhost:" + port}})
	if err == nil {
		assert.Equal(t, 404, got, "CONNECT")
	}
	assert.EqualValues(t, 3, rig.local.Load(), "only the three local requests reached the chain")
}
