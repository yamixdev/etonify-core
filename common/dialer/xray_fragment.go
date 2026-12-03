package dialer

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"sync"
	"time"

	"github.com/sagernet/sing-box/option"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/common/pipe"
)

type xrayFragmentDialer struct {
	N.Dialer
	options *option.XrayFragmentOptions
}

func newXrayFragmentDialer(upstream N.Dialer, options *option.XrayFragmentOptions) (N.Dialer, error) {
	if len(options.Lengths) == 0 || len(options.Lengths) > 64 || len(options.Delays) > 64 {
		return nil, errors.New("invalid Xray fragment segment configuration")
	}
	for _, lengths := range options.Lengths {
		if !validFragmentRange(lengths, 0, 1<<31-1) {
			return nil, errors.New("invalid Xray fragment length")
		}
	}
	if options.Lengths[len(options.Lengths)-1][0] == 0 {
		return nil, errors.New("last Xray fragment length must be positive")
	}
	for _, delays := range options.Delays {
		if !validFragmentRange(delays, 0, 10_000) {
			return nil, errors.New("invalid Xray fragment delay")
		}
	}
	if options.PacketRange != nil &&
		(options.TLSHello || !validFragmentRange(options.PacketRange, 1, 1<<31-1)) {
		return nil, errors.New("invalid Xray fragment packet range")
	}
	if options.MaxSplit != nil && !validFragmentRange(options.MaxSplit, 0, 1<<31-1) {
		return nil, errors.New("invalid Xray fragment split limit")
	}
	return &xrayFragmentDialer{Dialer: upstream, options: options}, nil
}

func validFragmentRange(bounds []int, min, max int) bool {
	return len(bounds) == 2 && bounds[0] >= min && bounds[0] <= bounds[1] && bounds[1] <= max
}

func (d *xrayFragmentDialer) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	conn, err := d.Dialer.DialContext(ctx, network, destination)
	if err != nil || N.NetworkName(network) != N.NetworkTCP {
		return conn, err
	}
	return &xrayFragmentConn{
		Conn: conn, options: d.options, closed: make(chan struct{}),
		writeDeadline: pipe.MakeDeadline(),
	}, nil
}

type xrayFragmentConn struct {
	net.Conn
	options       *option.XrayFragmentOptions
	writes        uint64
	writeMu       sync.Mutex
	once          sync.Once
	closed        chan struct{}
	writeDeadline pipe.Deadline
}

func (c *xrayFragmentConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

func (c *xrayFragmentConn) CloseRead() error {
	return N.CloseRead(c.Conn)
}

func (c *xrayFragmentConn) CloseWrite() error {
	return N.CloseWrite(c.Conn)
}

func (c *xrayFragmentConn) SetDeadline(t time.Time) error {
	if err := c.Conn.SetDeadline(t); err != nil {
		return err
	}
	c.writeDeadline.Set(t)
	return nil
}

func (c *xrayFragmentConn) SetWriteDeadline(t time.Time) error {
	if err := c.Conn.SetWriteDeadline(t); err != nil {
		return err
	}
	c.writeDeadline.Set(t)
	return nil
}

func (c *xrayFragmentConn) Write(data []byte) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.writes++

	if c.options.TLSHello {
		if c.writes != 1 || len(data) <= 5 || data[0] != 22 {
			return c.Conn.Write(data)
		}
		end := 5 + int(binary.BigEndian.Uint16(data[3:5]))
		if end <= 5 || end > len(data) {
			return c.Conn.Write(data)
		}
		return c.writeHello(data, end)
	}
	if len(c.options.PacketRange) != 0 &&
		(c.writes < uint64(c.options.PacketRange[0]) || c.writes > uint64(c.options.PacketRange[1])) {
		return c.Conn.Write(data)
	}
	limit := fragmentSample(c.options.MaxSplit)
	for offset, segment := 0, 0; offset < len(data); segment++ {
		size := c.segmentLength(len(data)-offset, segment, limit)
		n, err := c.writeSegment(data[offset:offset+size], segment)
		offset += n
		if err != nil {
			return offset, err
		}
	}
	return len(data), nil
}

func (c *xrayFragmentConn) writeHello(data []byte, end int) (int, error) {
	var merged []byte
	merge := len(c.options.Delays) == 0 ||
		(len(c.options.Delays) == 1 && c.options.Delays[0][1] == 0)
	limit := fragmentSample(c.options.MaxSplit)
	for offset, segment := 5, 0; offset < end; segment++ {
		size := c.segmentLength(end-offset, segment, limit)
		header := [5]byte{data[0], data[1], data[2]}
		binary.BigEndian.PutUint16(header[3:], uint16(size))
		if merge {
			merged = append(append(merged, header[:]...), data[offset:offset+size]...)
		} else {
			record := append(make([]byte, 0, 5+size), header[:]...)
			record = append(record, data[offset:offset+size]...)
			if _, err := c.writeSegment(record, segment); err != nil {
				return 0, err
			}
		}
		offset += size
	}
	if merge {
		if _, err := c.writeSegment(merged, 0); err != nil {
			return 0, err
		}
	}
	if end < len(data) {
		n, err := c.Conn.Write(data[end:])
		return end + n, err
	}
	return end, nil
}

func (c *xrayFragmentConn) segmentLength(remaining, segment, limit int) int {
	if limit != 0 && segment+1 >= limit {
		return remaining
	}
	return min(remaining, fragmentSample(c.options.Lengths[min(segment, len(c.options.Lengths)-1)]))
}

func (c *xrayFragmentConn) writeSegment(data []byte, segment int) (int, error) {
	n, err := c.Conn.Write(data)
	if err != nil {
		return n, err
	}
	if n != len(data) {
		return n, io.ErrShortWrite
	}
	if len(c.options.Delays) != 0 {
		delay := fragmentSample(c.options.Delays[min(segment, len(c.options.Delays)-1)])
		if delay != 0 {
			timer := time.NewTimer(time.Duration(delay) * time.Millisecond)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-c.closed:
				return n, net.ErrClosed
			case <-c.writeDeadline.Wait():
				return n, os.ErrDeadlineExceeded
			}
		}
	}
	return n, nil
}

// Xray's range end is exclusive for sampled values.
func fragmentSample(bounds []int) int {
	if len(bounds) == 0 {
		return 0
	}
	if bounds[0] == bounds[1] {
		return bounds[0]
	}
	return bounds[0] + rand.IntN(bounds[1]-bounds[0])
}
