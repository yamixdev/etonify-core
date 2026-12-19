package v2rayhttp

import (
	"context"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/common/badhttp"
	"github.com/sagernet/sing-box/common/tls"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing-box/transport/http2client"
	E "github.com/sagernet/sing/common/exceptions"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"golang.org/x/net/http/httpguts"
)

var (
	_ adapter.V2RayClientTransport          = (*Client)(nil)
	_ adapter.V2RayMultiplexClientTransport = (*http2Client)(nil)
)

type Client struct {
	rawTCP     bool
	dialer     N.Dialer
	serverAddr M.Socksaddr
	hosts      []string
	request    http.Request
}

type http2Client struct {
	*http2client.Client
	hosts   []string
	request http2client.Request
}

func NewClient(ctx context.Context, dialer N.Dialer, serverAddr M.Socksaddr, options option.V2RayHTTPOptions, tlsConfig tls.Config) (adapter.V2RayClientTransport, error) {
	if options.Method == "" {
		if options.RawTCP {
			options.Method = http.MethodGet
		} else {
			options.Method = http.MethodPut
		}
	}
	headers := options.Headers.Build()
	if options.RawTCP {
		if !httpguts.ValidHeaderFieldName(options.Method) {
			return nil, E.New("invalid TCP HTTP method")
		}
		for _, host := range options.Host {
			if !httpguts.ValidHostHeader(host) {
				return nil, E.New("invalid TCP HTTP host")
			}
		}
		for name, values := range headers {
			if !httpguts.ValidHeaderFieldName(name) {
				return nil, E.New("invalid TCP HTTP header name")
			}
			for _, value := range values {
				if !httpguts.ValidHeaderFieldValue(value) {
					return nil, E.New("invalid TCP HTTP header value")
				}
			}
		}
	}
	var requestURL url.URL
	if tlsConfig == nil {
		requestURL.Scheme = "http"
	} else {
		requestURL.Scheme = "https"
	}
	requestURL.Host = serverAddr.String()
	if options.RawTCP {
		path := options.Path
		if !strings.HasPrefix(path, "/") {
			path = "/" + path
		}
		target, err := url.ParseRequestURI(path)
		if err != nil {
			return nil, E.Cause(err, "parse TCP request target")
		}
		requestURL.Path, requestURL.RawPath = target.Path, target.RawPath
		requestURL.RawQuery, requestURL.ForceQuery = target.RawQuery, target.ForceQuery
	} else {
		requestURL.Path = options.Path
		if err := badhttp.URLSetPath(&requestURL, options.Path); err != nil {
			return nil, E.Cause(err, "parse path")
		}
		if !strings.HasPrefix(requestURL.Path, "/") {
			requestURL.Path = "/" + requestURL.Path
		}
	}
	hosts := options.Host
	if len(hosts) == 0 {
		if tlsConfig != nil && !options.RawTCP {
			// https://github.com/v2fly/v2ray-core/blob/master/transport/internet/http/config.go#L13
			hosts = []string{"www.example.com"}
		} else if serverAddr.IsIPv6() {
			hosts = []string{"[" + serverAddr.AddrString() + "]"}
		} else {
			hosts = []string{serverAddr.AddrString()}
		}
	}
	if options.RawTCP || tlsConfig == nil {
		if tlsConfig != nil {
			dialer = tls.NewDialer(dialer, tlsConfig)
		}
		return &Client{
			rawTCP:     options.RawTCP,
			dialer:     dialer,
			serverAddr: serverAddr,
			hosts:      hosts,
			request: http.Request{
				Method: options.Method,
				URL:    &requestURL,
				Header: headers,
			},
		}, nil
	}
	header, err := http2client.NewHeader(headers)
	if err != nil {
		return nil, err
	}
	if len(tlsConfig.NextProtos()) == 0 {
		tlsConfig.SetNextProtos([]string{"h2"})
	}
	return &http2Client{
		Client: http2client.NewClient(http2client.Config{
			SendPingTimeout: time.Duration(options.IdleTimeout),
			PingTimeout:     time.Duration(options.PingTimeout),
		}, http2client.NewDialFunc(tls.NewDialer(dialer, tlsConfig), serverAddr)),
		hosts: hosts,
		request: http2client.Request{
			Method: options.Method,
			Scheme: "https",
			Path:   requestURL.RequestURI(),
			Header: header,
		},
	}, nil
}

func (c *Client) DialContext(ctx context.Context) (net.Conn, error) {
	conn, err := c.dialer.DialContext(ctx, N.NetworkTCP, c.serverAddr)
	if err != nil {
		return nil, err
	}

	request := c.request
	request.Header = request.Header.Clone()
	request.Host = c.hosts[rand.Intn(len(c.hosts))]

	if c.rawTCP {
		for key, values := range request.Header {
			if len(values) > 1 {
				request.Header[key] = []string{values[rand.Intn(len(values))]}
			}
		}
	}
	httpConn := NewHTTP1Conn(conn, &request)
	httpConn.rawTCP = c.rawTCP
	return httpConn, nil
}

func (c *Client) MultiplexEnabled() bool { return false }

func (c *Client) Close() error {
	return nil
}

func (c *http2Client) DialContext(ctx context.Context) (net.Conn, error) {
	request := c.request
	request.Authority = c.hosts[rand.Intn(len(c.hosts))]
	deadline, hasDeadline := ctx.Deadline()
	if !hasDeadline {
		deadline = time.Now().Add(C.TCPTimeout)
	}
	request.ResponseDeadline = deadline
	stream, _, err := c.Open(ctx, request)
	if err != nil {
		return nil, err
	}
	return stream, nil
}

func (c *http2Client) MultiplexEnabled() bool {
	return true
}
