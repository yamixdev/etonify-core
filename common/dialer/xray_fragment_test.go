package dialer

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/sagernet/sing-box/option"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/stretchr/testify/require"
)

type fragmentTestDialer struct {
	N.Dialer
	conn net.Conn
}

func (d fragmentTestDialer) DialContext(context.Context, string, M.Socksaddr) (net.Conn, error) {
	return d.conn, nil
}

type fragmentTestConn struct {
	net.Conn
	writes [][]byte
}

func (c *fragmentTestConn) Write(data []byte) (int, error) {
	c.writes = append(c.writes, append([]byte(nil), data...))
	return len(data), nil
}

func TestXrayFragmentTLSRecordsAndTrailingData(t *testing.T) {
	upstream := &fragmentTestConn{}
	d, err := newXrayFragmentDialer(fragmentTestDialer{conn: upstream}, &option.XrayFragmentOptions{
		TLSHello: true,
		Lengths:  [][]int{{2, 2}},
		MaxSplit: []int{2, 2},
	})
	require.NoError(t, err)
	conn, err := d.DialContext(context.Background(), "tcp4", M.Socksaddr{})
	require.NoError(t, err)
	hello := []byte{22, 3, 1, 0, 5, 1, 2, 3, 4, 5, 20, 3, 3, 0, 1, 1}
	n, err := conn.Write(hello)
	require.NoError(t, err)
	require.Equal(t, len(hello), n)
	_, err = conn.Write(hello)
	require.NoError(t, err)
	require.Equal(t, [][]byte{
		{22, 3, 1, 0, 2, 1, 2, 22, 3, 1, 0, 3, 3, 4, 5},
		{20, 3, 3, 0, 1, 1},
		hello,
	}, upstream.writes)

	packetConn, err := d.DialContext(context.Background(), "udp", M.Socksaddr{})
	require.NoError(t, err)
	require.Same(t, upstream, packetConn)
}

func TestXrayFragmentOnlySplitsConfiguredWrites(t *testing.T) {
	upstream := &fragmentTestConn{}
	d, err := newXrayFragmentDialer(fragmentTestDialer{conn: upstream}, &option.XrayFragmentOptions{
		PacketRange: []int{2, 2},
		Lengths:     [][]int{{1, 1}, {2, 2}},
	})
	require.NoError(t, err)
	conn, err := d.DialContext(context.Background(), "tcp", M.Socksaddr{})
	require.NoError(t, err)
	for range 3 {
		n, writeErr := conn.Write([]byte("abcd"))
		require.NoError(t, writeErr)
		require.Equal(t, 4, n)
	}
	require.Equal(t, [][]byte{[]byte("abcd"), []byte("a"), []byte("bc"), []byte("d"), []byte("abcd")}, upstream.writes)
	_, err = newXrayFragmentDialer(d, &option.XrayFragmentOptions{Lengths: [][]int{{0, 0}}})
	require.Error(t, err)
}

func TestXrayFragmentTLSHandshake(t *testing.T) {
	server := httptest.NewTLSServer(http.NotFoundHandler())
	defer server.Close()
	address := server.Listener.Addr().String()
	upstream, err := net.DialTimeout("tcp", address, time.Second)
	require.NoError(t, err)
	defer upstream.Close()
	d, err := newXrayFragmentDialer(fragmentTestDialer{conn: upstream}, &option.XrayFragmentOptions{
		TLSHello: true,
		Lengths:  [][]int{{8, 8}, {64, 64}},
	})
	require.NoError(t, err)
	conn, err := d.DialContext(context.Background(), "tcp", M.Socksaddr{})
	require.NoError(t, err)
	host, _, err := net.SplitHostPort(address)
	require.NoError(t, err)
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	client := tls.Client(conn, &tls.Config{ServerName: host, RootCAs: roots})
	defer client.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	require.NoError(t, client.HandshakeContext(ctx))
}

func TestXrayFragmentDelayHonorsWriteDeadline(t *testing.T) {
	upstream, peer := net.Pipe()
	defer peer.Close()
	d, err := newXrayFragmentDialer(fragmentTestDialer{conn: upstream}, &option.XrayFragmentOptions{
		Lengths: [][]int{{1, 1}},
		Delays:  [][]int{{10000, 10000}},
	})
	require.NoError(t, err)
	conn, err := d.DialContext(context.Background(), "tcp", M.Socksaddr{})
	require.NoError(t, err)
	defer conn.Close()
	writeResult := make(chan error, 1)
	go func() {
		n, writeErr := conn.Write([]byte{1, 2})
		if n != 1 {
			writeErr = errors.New("expected exactly one byte written")
		}
		writeResult <- writeErr
	}()

	require.NoError(t, peer.SetReadDeadline(time.Now().Add(time.Second)))
	got := make([]byte, 1)
	_, err = io.ReadFull(peer, got)
	require.NoError(t, err)
	require.Equal(t, []byte{1}, got)
	require.NoError(t, conn.SetWriteDeadline(time.Now().Add(20*time.Millisecond)))
	select {
	case err = <-writeResult:
		require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	case <-time.After(time.Second):
		t.Fatal("write did not stop at the deadline")
	}
}
