package v2rayhttp

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/sagernet/sing-box/transport/http2client"
	"golang.org/x/net/http2"
)

func TestResetIdleHTTP2Transport(t *testing.T) {
	client := http2client.NewClient(http2client.Config{}, nil)
	client.CloseIdleConnections()
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestResetActiveHTTP2Transport(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client := http2client.NewClient(http2client.Config{}, func(context.Context) (net.Conn, bool, error) {
		c, s := net.Pipe()
		go new(http2.Server).ServeConn(s, &http2.ServeConnOpts{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("ok"))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		})})
		return c, true, nil
	})
	defer client.Close()
	for range 2 {
		deadline, _ := ctx.Deadline()
		stream, _, err := client.Open(ctx, http2client.Request{Method: "POST", Authority: "example.org", Scheme: "https", Path: "/", ResponseDeadline: deadline})
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			var b [2]byte
			_, err := io.ReadFull(stream, b[:])
			if err == nil && string(b[:]) != "ok" {
				err = io.ErrUnexpectedEOF
			}
			done <- err
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		if err = client.Close(); err != nil {
			t.Fatal(err)
		}
		go func() { _, err := stream.Read(make([]byte, 1)); done <- err }()
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("stream survived transport reset")
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}
