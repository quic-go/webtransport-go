package webtransport_test

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/quic-go/webtransport-go"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"github.com/quic-go/quic-go/quicvarint"

	"github.com/stretchr/testify/require"
)

const (
	webTransportFrameType     = 0x41
	webTransportUniStreamType = 0x54
)

func scaleDuration(d time.Duration) time.Duration {
	if os.Getenv("CI") != "" {
		return 5 * d
	}
	return d
}

func addHandler(t *testing.T, s *webtransport.Server, connHandler func(*webtransport.Session)) {
	t.Helper()

	mux := http.NewServeMux()
	mux.HandleFunc("/webtransport", func(w http.ResponseWriter, r *http.Request) {
		conn, err := s.Upgrade(w, r)
		if err != nil {
			t.Logf("upgrading failed: %s", err)
			w.WriteHeader(404)
			return
		}
		connHandler(conn)
	})
	s.H3.Handler = mux
}

func TestUpgradeFailures(t *testing.T) {
	var s webtransport.Server

	t.Run("wrong request method", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/webtransport", nil)
		_, err := s.Upgrade(httptest.NewRecorder(), req)
		require.EqualError(t, err, "expected CONNECT request, got GET")
	})

	t.Run("wrong protocol", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodConnect, "/webtransport", nil)
		_, err := s.Upgrade(httptest.NewRecorder(), req)
		require.EqualError(t, err, "unexpected protocol: HTTP/1.1")
	})
}

func TestUpgradeProtocolAcceptance(t *testing.T) {
	var s webtransport.Server

	t.Run("accepts webtransport-h3", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodConnect, "/webtransport", nil)
		req.Proto = "webtransport-h3"
		_, err := s.Upgrade(httptest.NewRecorder(), req)
		require.EqualError(t, err, "webtransport: missing QUIC connection")
	})

	t.Run("accepts legacy webtransport", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodConnect, "/webtransport", nil)
		req.Proto = "webtransport"
		_, err := s.Upgrade(httptest.NewRecorder(), req)
		require.EqualError(t, err, "webtransport: missing QUIC connection")
	})

	t.Run("rejects unknown protocol", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodConnect, "/webtransport", nil)
		req.Proto = "websocket"
		_, err := s.Upgrade(httptest.NewRecorder(), req)
		require.EqualError(t, err, "unexpected protocol: websocket")
	})
}

//nolint:unparam
func createStreamAndWrite(t *testing.T, conn *quic.Conn, sessionID uint64, data []byte) *quic.Stream {
	t.Helper()

	str, err := conn.OpenStream()
	require.NoError(t, err)
	var buf []byte
	buf = quicvarint.Append(buf, webTransportFrameType)
	buf = quicvarint.Append(buf, sessionID) // stream ID of the stream used to establish the WebTransport session.
	buf = append(buf, data...)
	_, err = str.Write(buf)
	require.NoError(t, err)
	require.NoError(t, str.Close())
	return str
}

func TestServerClosesConnectionForInvalidSessionID(t *testing.T) {
	s := webtransport.Server{H3: &http3.Server{TLSConfig: webtransport.TLSConf}}
	defer s.Close()

	udpConn, err := net.ListenUDP("udp", nil)
	require.NoError(t, err)
	defer udpConn.Close()
	webtransport.ConfigureHTTP3Server(s.H3)
	go s.Serve(udpConn)
	addr := fmt.Sprintf("localhost:%d", udpConn.LocalAddr().(*net.UDPAddr).Port)

	for _, tt := range []struct {
		name       string
		streamType uint64
	}{{"bidirectional", webTransportFrameType}, {"unidirectional", webTransportUniStreamType}} {
		t.Run(tt.name, func(t *testing.T) {
			conn, err := quic.DialAddr(
				context.Background(),
				addr,
				&tls.Config{RootCAs: webtransport.CertPool, NextProtos: []string{http3.NextProtoH3}},
				&quic.Config{EnableDatagrams: true, EnableStreamResetPartialDelivery: true},
			)
			require.NoError(t, err)
			defer conn.CloseWithError(0, "")

			var str io.WriteCloser
			if tt.streamType == webTransportUniStreamType {
				str, err = conn.OpenUniStream()
			} else {
				str, err = conn.OpenStream()
			}
			require.NoError(t, err)
			_, err = str.Write(quicvarint.Append(quicvarint.Append(nil, tt.streamType), 1))
			require.NoError(t, err)
			require.NoError(t, str.Close())

			select {
			case <-conn.Context().Done():
				require.ErrorIs(t,
					context.Cause(conn.Context()),
					&quic.ApplicationError{ErrorCode: quic.ApplicationErrorCode(http3.ErrCodeIDError), Remote: true},
				)
			case <-time.After(scaleDuration(time.Second)):
				t.Fatal("timeout waiting for connection to close")
			}
		})
	}
}

type truncatableStream interface {
	io.WriteCloser
	CancelWrite(quic.StreamErrorCode)
	SetReliableBoundary()
}

// testTruncatedStreamHeaders opens more streams than the peer allows,
// ending each of them before the WebTransport stream header is complete.
// This only works if the peer releases the stream credit for these streams.
// For bidirectional streams, it checks the error code the peer resets the stream with:
// peekErrCode if the stream ended before the frame type, H3_GENERAL_PROTOCOL_ERROR otherwise.
func testTruncatedStreamHeaders(t *testing.T, maxStreams int, peekErrCode http3.ErrCode, newConn func(*testing.T) *quic.Conn) {
	for _, tt := range []struct {
		name       string
		streamType uint64
	}{{"bidirectional", webTransportFrameType}, {"unidirectional", webTransportUniStreamType}} {
		for _, tc := range []struct {
			name       string
			beforeType bool
			truncate   func(*testing.T, truncatableStream, uint64)
		}{
			{"reset before the stream type", true, func(t *testing.T, str truncatableStream, _ uint64) {
				str.CancelWrite(42)
			}},
			{"FIN before the stream type", true, func(t *testing.T, str truncatableStream, _ uint64) {
				require.NoError(t, str.Close())
			}},
			{"FIN after the stream type", false, func(t *testing.T, str truncatableStream, streamType uint64) {
				_, err := str.Write(quicvarint.Append(nil, streamType))
				require.NoError(t, err)
				require.NoError(t, str.Close())
			}},
			{"reset after the stream type", false, func(t *testing.T, str truncatableStream, streamType uint64) {
				_, err := str.Write(quicvarint.Append(nil, streamType))
				require.NoError(t, err)
				str.SetReliableBoundary()
				str.CancelWrite(42)
			}},
		} {
			t.Run(fmt.Sprintf("%s, %s", tt.name, tc.name), func(t *testing.T) {
				conn := newConn(t)
				for i := range 3 * maxStreams {
					ctx, cancel := context.WithTimeout(t.Context(), scaleDuration(time.Second))
					defer cancel()
					if tt.streamType == webTransportUniStreamType {
						str, err := conn.OpenUniStreamSync(ctx)
						require.NoError(t, err, "opening stream %d", i)
						tc.truncate(t, str, tt.streamType)
						continue
					}

					str, err := conn.OpenStreamSync(ctx)
					require.NoError(t, err, "opening stream %d", i)
					tc.truncate(t, str, tt.streamType)
					errCode := http3.ErrCodeGeneralProtocolError
					if tc.beforeType {
						errCode = peekErrCode
					}
					str.SetReadDeadline(time.Now().Add(scaleDuration(time.Second)))
					_, err = str.Read([]byte{0})
					require.ErrorIs(t, err, &quic.StreamError{
						StreamID:  str.StreamID(),
						ErrorCode: quic.StreamErrorCode(errCode),
						Remote:    true,
					})
				}
			})
		}
	}
}

func TestServerReleasesStreamCreditForTruncatedHeaders(t *testing.T) {
	const maxStreams = 2
	s := webtransport.Server{H3: &http3.Server{
		TLSConfig:  webtransport.TLSConf,
		QUICConfig: &quic.Config{MaxIncomingStreams: maxStreams, MaxIncomingUniStreams: maxStreams},
	}}
	defer s.Close()

	udpConn, err := net.ListenUDP("udp", nil)
	require.NoError(t, err)
	defer udpConn.Close()
	webtransport.ConfigureHTTP3Server(s.H3)
	go s.Serve(udpConn)
	addr := fmt.Sprintf("localhost:%d", udpConn.LocalAddr().(*net.UDPAddr).Port)

	// a bidirectional stream might also have been an HTTP/3 request stream
	testTruncatedStreamHeaders(t, maxStreams, http3.ErrCodeRequestIncomplete, func(t *testing.T) *quic.Conn {
		conn, err := quic.DialAddr(
			t.Context(),
			addr,
			&tls.Config{RootCAs: webtransport.CertPool, NextProtos: []string{http3.NextProtoH3}},
			&quic.Config{EnableDatagrams: true, EnableStreamResetPartialDelivery: true},
		)
		require.NoError(t, err)
		t.Cleanup(func() { conn.CloseWithError(0, "") })
		return conn
	})
}

func TestServerReorderedUpgradeRequest(t *testing.T) {
	s := webtransport.Server{
		H3: &http3.Server{TLSConfig: webtransport.TLSConf},
	}
	defer s.Close()
	connChan := make(chan *webtransport.Session)
	addHandler(t, &s, func(c *webtransport.Session) {
		connChan <- c
	})

	udpConn, err := net.ListenUDP("udp", nil)
	require.NoError(t, err)
	port := udpConn.LocalAddr().(*net.UDPAddr).Port
	webtransport.ConfigureHTTP3Server(s.H3)
	go s.Serve(udpConn)

	cconn, err := quic.DialAddr(
		context.Background(),
		fmt.Sprintf("localhost:%d", port),
		&tls.Config{RootCAs: webtransport.CertPool, NextProtos: []string{http3.NextProtoH3}},
		&quic.Config{EnableDatagrams: true, EnableStreamResetPartialDelivery: true},
	)
	require.NoError(t, err)
	// Open a new stream for a WebTransport session we'll establish later. Stream ID: 0.
	createStreamAndWrite(t, cconn, 4, []byte("foobar"))
	tr := &http3.Transport{EnableDatagrams: true}
	conn := tr.NewClientConn(cconn)

	// make sure this request actually arrives first
	time.Sleep(scaleDuration(50 * time.Millisecond))

	// Create a new WebTransport session. Stream ID: 4.
	str, err := conn.OpenRequestStream(context.Background())
	require.NoError(t, err)
	require.NoError(t, str.SendRequestHeader(
		webtransport.NewWebTransportRequest(t, fmt.Sprintf("https://localhost:%d/webtransport", port)),
	))
	rsp, err := str.ReadResponse()
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rsp.StatusCode)
	sconn := <-connChan
	defer sconn.CloseWithError(0, "")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	sstr, err := sconn.AcceptStream(ctx)
	require.NoError(t, err)
	data, err := io.ReadAll(sstr)
	require.NoError(t, err)
	require.Equal(t, []byte("foobar"), data)

	// Establish another stream and make sure it's accepted now.
	createStreamAndWrite(t, cconn, 4, []byte("raboof"))
	ctx, cancel = context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	sstr, err = sconn.AcceptStream(ctx)
	require.NoError(t, err)
	data, err = io.ReadAll(sstr)
	require.NoError(t, err)
	require.Equal(t, []byte("raboof"), data)
}

func TestServerReorderedUpgradeRequestTimeout(t *testing.T) {
	timeout := scaleDuration(100 * time.Millisecond)
	s := webtransport.Server{
		H3:                &http3.Server{TLSConfig: webtransport.TLSConf, EnableDatagrams: true},
		ReorderingTimeout: timeout,
	}
	defer s.Close()
	connChan := make(chan *webtransport.Session)
	addHandler(t, &s, func(c *webtransport.Session) {
		connChan <- c
	})

	udpConn, err := net.ListenUDP("udp", nil)
	require.NoError(t, err)
	port := udpConn.LocalAddr().(*net.UDPAddr).Port
	webtransport.ConfigureHTTP3Server(s.H3)
	go s.Serve(udpConn)

	cconn, err := quic.DialAddr(
		context.Background(),
		fmt.Sprintf("localhost:%d", port),
		&tls.Config{RootCAs: webtransport.CertPool, NextProtos: []string{http3.NextProtoH3}},
		&quic.Config{EnableDatagrams: true},
	)
	require.NoError(t, err)

	// Open a new stream for a WebTransport session we'll establish later. Stream ID: 0.
	str := createStreamAndWrite(t, cconn, 4, []byte("foobar"))

	time.Sleep(2 * timeout)

	tr := &http3.Transport{EnableDatagrams: true}
	conn := tr.NewClientConn(cconn)

	// Reordering was too long. The stream should now have been reset by the server.
	_, err = str.Read([]byte{0})
	var streamErr *quic.StreamError
	require.ErrorAs(t, err, &streamErr)
	require.Equal(t, webtransport.WTBufferedStreamRejectedErrorCode, streamErr.ErrorCode)

	// Now establish the session. Make sure we don't accept the stream.
	requestStr, err := conn.OpenRequestStream(context.Background())
	require.NoError(t, err)
	require.NoError(t, requestStr.SendRequestHeader(
		webtransport.NewWebTransportRequest(t, fmt.Sprintf("https://localhost:%d/webtransport", port)),
	))
	rsp, err := requestStr.ReadResponse()
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rsp.StatusCode)
	sconn := <-connChan
	defer sconn.CloseWithError(0, "")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err = sconn.AcceptStream(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	// Establish another stream and make sure it's accepted now.
	createStreamAndWrite(t, cconn, 4, []byte("raboof"))
	ctx, cancel = context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	sstr, err := sconn.AcceptStream(ctx)
	require.NoError(t, err)
	data, err := io.ReadAll(sstr)
	require.NoError(t, err)
	require.Equal(t, []byte("raboof"), data)
}

func TestServerSettingsCheck(t *testing.T) {
	timeout := scaleDuration(150 * time.Millisecond)
	s := webtransport.Server{
		H3:                &http3.Server{TLSConfig: webtransport.TLSConf, EnableDatagrams: true},
		ReorderingTimeout: timeout,
	}
	errChan := make(chan error, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/webtransport", func(w http.ResponseWriter, r *http.Request) {
		_, err := s.Upgrade(w, r)
		w.WriteHeader(http.StatusNotImplemented)
		errChan <- err
	})
	s.H3.Handler = mux
	udpConn, err := net.ListenUDP("udp", nil)
	require.NoError(t, err)
	port := udpConn.LocalAddr().(*net.UDPAddr).Port
	webtransport.ConfigureHTTP3Server(s.H3)
	go s.Serve(udpConn)

	cconn, err := quic.DialAddr(
		context.Background(),
		fmt.Sprintf("localhost:%d", port),
		&tls.Config{RootCAs: webtransport.CertPool, NextProtos: []string{http3.NextProtoH3}},
		&quic.Config{EnableDatagrams: true},
	)
	require.NoError(t, err)
	tr := &http3.Transport{EnableDatagrams: false}
	conn := tr.NewClientConn(cconn)
	requestStr, err := conn.OpenRequestStream(context.Background())
	require.NoError(t, err)
	require.NoError(t, requestStr.SendRequestHeader(
		webtransport.NewWebTransportRequest(t, fmt.Sprintf("https://localhost:%d/webtransport", port)),
	))
	rsp, err := requestStr.ReadResponse()
	require.NoError(t, err)
	require.Equal(t, http.StatusNotImplemented, rsp.StatusCode)

	require.ErrorContains(t, <-errChan, "webtransport: missing datagram support")
}

func TestServerRejectsPooledSessionWithoutFlowControl(t *testing.T) {
	s := webtransport.Server{H3: &http3.Server{TLSConfig: webtransport.TLSConf}}
	defer s.Close()

	s.H3.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = s.Upgrade(w, r)
	})

	udpConn, err := net.ListenUDP("udp", nil)
	require.NoError(t, err)
	defer udpConn.Close()
	webtransport.ConfigureHTTP3Server(s.H3)
	go s.Serve(udpConn)

	ctx, cancel := context.WithTimeout(context.Background(), scaleDuration(time.Second))
	defer cancel()
	cconn, err := quic.DialAddr(
		ctx,
		fmt.Sprintf("localhost:%d", udpConn.LocalAddr().(*net.UDPAddr).Port),
		&tls.Config{RootCAs: webtransport.CertPool, NextProtos: []string{http3.NextProtoH3}},
		&quic.Config{EnableDatagrams: true, EnableStreamResetPartialDelivery: true},
	)
	require.NoError(t, err)
	defer cconn.CloseWithError(0, "")

	tr := &http3.Transport{EnableDatagrams: true}
	conn := tr.NewClientConn(cconn)
	url := fmt.Sprintf("https://localhost:%d/webtransport", udpConn.LocalAddr().(*net.UDPAddr).Port)

	first, err := conn.OpenRequestStream(ctx)
	require.NoError(t, err)
	require.NoError(t, first.SendRequestHeader(webtransport.NewWebTransportRequest(t, url)))
	rsp, err := first.ReadResponse()
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rsp.StatusCode)

	second, err := conn.OpenRequestStream(ctx)
	require.NoError(t, err)
	require.NoError(t, second.SendRequestHeader(webtransport.NewWebTransportRequest(t, url)))
	_, err = second.ReadResponse()
	var streamErr *quic.StreamError
	require.ErrorAs(t, err, &streamErr)
	require.True(t, streamErr.Remote)
	require.Equal(t, quic.StreamErrorCode(http3.ErrCodeRequestRejected), streamErr.ErrorCode)
}

func TestServerUpgradeResponseWriteError(t *testing.T) {
	s := webtransport.Server{H3: &http3.Server{TLSConfig: webtransport.TLSConf}}
	defer s.Close()

	errChan := make(chan error, 1)
	s.H3.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done() // the client stopped reading the response
		_, err := s.Upgrade(w, r)
		errChan <- err
	})

	udpConn, err := net.ListenUDP("udp", nil)
	require.NoError(t, err)
	defer udpConn.Close()
	webtransport.ConfigureHTTP3Server(s.H3)
	go s.Serve(udpConn)

	ctx, cancel := context.WithTimeout(context.Background(), scaleDuration(time.Second))
	defer cancel()
	addr := fmt.Sprintf("localhost:%d", udpConn.LocalAddr().(*net.UDPAddr).Port)
	cconn, err := quic.DialAddr(
		ctx,
		addr,
		&tls.Config{RootCAs: webtransport.CertPool, NextProtos: []string{http3.NextProtoH3}},
		&quic.Config{EnableDatagrams: true, EnableStreamResetPartialDelivery: true},
	)
	require.NoError(t, err)
	defer cconn.CloseWithError(0, "")

	tr := &http3.Transport{EnableDatagrams: true}
	str, err := tr.NewClientConn(cconn).OpenRequestStream(ctx)
	require.NoError(t, err)
	require.NoError(t, str.SendRequestHeader(webtransport.NewWebTransportRequest(t, "https://"+addr+"/webtransport")))
	str.CancelRead(1337)

	expected := &quic.StreamError{StreamID: str.StreamID(), ErrorCode: 1337, Remote: true}
	select {
	case err := <-errChan:
		require.ErrorIs(t, err, expected)
	case <-ctx.Done():
		t.Fatal("timeout")
	}
	// the session is closed
	require.NoError(t, str.SetWriteDeadline(time.Now().Add(scaleDuration(time.Second))))
	for err == nil {
		_, err = str.Write([]byte("foobar"))
	}
	require.ErrorIs(t, err, expected)
}

func TestImmediateClose(t *testing.T) {
	s := webtransport.Server{H3: &http3.Server{}}
	require.NoError(t, s.Close())
}

func TestServerConnectionStateChecks(t *testing.T) {
	tests := []struct {
		name                     string
		enableDatagrams          bool
		enableStreamResetPartial bool
		wantErr                  string
	}{
		{
			name:                     "missing datagram support",
			enableDatagrams:          false,
			enableStreamResetPartial: true,
			wantErr:                  "webtransport: QUIC DATAGRAM support required",
		},
		{
			name:                     "missing stream reset partial delivery support",
			enableDatagrams:          true,
			enableStreamResetPartial: false,
			wantErr:                  "webtransport: QUIC Stream Resets with Partial Delivery required",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := webtransport.Server{H3: &http3.Server{TLSConfig: webtransport.TLSConf}}
			defer s.Close()

			serverConn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
			require.NoError(t, err)
			defer serverConn.Close()

			clientConn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
			require.NoError(t, err)
			defer clientConn.Close()

			ln, err := quic.ListenEarly(serverConn, webtransport.TLSConf, &quic.Config{
				EnableDatagrams:                  tt.enableDatagrams,
				EnableStreamResetPartialDelivery: tt.enableStreamResetPartial,
			})
			require.NoError(t, err)
			defer ln.Close()

			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_, err = quic.DialEarly(ctx, clientConn, ln.Addr(), &tls.Config{
				ServerName: "localhost",
				NextProtos: []string{http3.NextProtoH3},
				RootCAs:    webtransport.CertPool,
			}, &quic.Config{
				EnableDatagrams:                  tt.enableDatagrams,
				EnableStreamResetPartialDelivery: tt.enableStreamResetPartial,
			})
			require.NoError(t, err)

			qconn, err := ln.Accept(ctx)
			require.NoError(t, err)
			defer qconn.CloseWithError(0, "")

			require.ErrorContains(t, s.ServeQUICConn(qconn), tt.wantErr)
		})
	}
}

func TestListenAndServeCloseClosesUDPConn(t *testing.T) {
	udpConn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	udpAddr := udpConn.LocalAddr().(*net.UDPAddr)
	addr := udpAddr.String()
	require.NoError(t, udpConn.Close())

	s := webtransport.Server{H3: &http3.Server{Addr: addr, TLSConfig: webtransport.TLSConf}}
	webtransport.ConfigureHTTP3Server(s.H3)

	serveErr := make(chan error, 1)
	go func() { serveErr <- s.ListenAndServe() }()

	require.Eventually(t, func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), scaleDuration(100*time.Millisecond))
		defer cancel()
		conn, err := quic.DialAddr(
			ctx,
			addr,
			&tls.Config{
				RootCAs:    webtransport.CertPool,
				ServerName: "localhost",
				NextProtos: []string{http3.NextProtoH3},
			},
			&quic.Config{EnableDatagrams: true, EnableStreamResetPartialDelivery: true},
		)
		if err != nil {
			return false
		}
		conn.CloseWithError(quic.ApplicationErrorCode(http3.ErrCodeNoError), "")
		return true
	}, scaleDuration(5*time.Second), scaleDuration(20*time.Millisecond))

	require.NoError(t, s.Close())

	again, err := net.ListenUDP("udp", udpAddr)
	require.NoError(t, err)
	require.NoError(t, again.Close())

	select {
	case <-serveErr:
	case <-time.After(time.Second):
		t.Fatal("ListenAndServe did not return after Close")
	}
}
