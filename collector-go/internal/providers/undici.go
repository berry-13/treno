package providers

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// undiciTransport is a minimal HTTP/1.1 RoundTripper that writes request
// headers exactly the way Node's fetch (undici) does — lowercase names, in
// undici's order:
//
//	host, connection: keep-alive, accept, user-agent, accept-language,
//	sec-fetch-mode, accept-encoding, <anything else>
//
// net/http always emits Host, User-Agent, then the remaining headers
// alphabetically with canonical casing, which is a cheap WAF fingerprint to
// differ on (ViaggiaTreno is plain HTTP behind Akamai, so header order is
// the only on-the-wire signal besides values). The TLS fingerprint (MIA) is
// not imitated. Responses are parsed with http.ReadResponse; connections
// are kept alive and reused for up to 4 s idle (undici's default), at most
// 4 idle per host.
type undiciTransport struct {
	dialer  net.Dialer
	tlsConf *tls.Config
	mu      sync.Mutex
	idle    map[string][]idleConn
	idleTTL time.Duration
	maxIdle int
}

type idleConn struct {
	c     net.Conn
	br    *bufio.Reader
	since time.Time
}

func newUndiciTransport() *undiciTransport {
	return &undiciTransport{
		dialer:  net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second},
		idle:    map[string][]idleConn{},
		idleTTL: 4 * time.Second,
		maxIdle: 4,
	}
}

// undiciOrder is the header emission order of undici's fetch.
var undiciOrder = []string{"Host", "Connection", "Accept", "User-Agent", "Accept-Language", "Sec-Fetch-Mode", "Accept-Encoding"}

// WriteRequestHead renders the request line + headers in undici order.
func WriteRequestHead(req *http.Request) string {
	var b strings.Builder
	path := req.URL.RequestURI()
	b.WriteString(req.Method + " " + path + " HTTP/1.1\r\n")
	h := req.Header.Clone()
	host := req.Host
	if host == "" {
		host = req.URL.Host
	}
	h.Set("Host", host)
	h.Set("Connection", "keep-alive")
	seen := map[string]bool{}
	for _, k := range undiciOrder {
		for _, v := range h.Values(k) {
			b.WriteString(strings.ToLower(k) + ": " + v + "\r\n")
		}
		seen[k] = true
	}
	var rest []string
	for k := range h {
		if !seen[http.CanonicalHeaderKey(k)] {
			rest = append(rest, k)
		}
	}
	sort.Strings(rest)
	for _, k := range rest {
		for _, v := range h[k] {
			b.WriteString(strings.ToLower(k) + ": " + v + "\r\n")
		}
	}
	b.WriteString("\r\n")
	return b.String()
}

func hostPort(u *http.Request) string {
	host := u.URL.Host
	if u.URL.Port() == "" {
		if u.URL.Scheme == "https" {
			host += ":443"
		} else {
			host += ":80"
		}
	}
	return u.URL.Scheme + "://" + host
}

func (t *undiciTransport) getIdle(key string) *idleConn {
	t.mu.Lock()
	defer t.mu.Unlock()
	list := t.idle[key]
	for len(list) > 0 {
		ic := list[len(list)-1]
		list = list[:len(list)-1]
		if time.Since(ic.since) < t.idleTTL {
			t.idle[key] = list
			return &ic
		}
		ic.c.Close()
	}
	t.idle[key] = list
	return nil
}

func (t *undiciTransport) putIdle(key string, ic idleConn) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.idle[key]) >= t.maxIdle {
		ic.c.Close()
		return
	}
	ic.since = time.Now()
	t.idle[key] = append(t.idle[key], ic)
}

func (t *undiciTransport) dial(ctx context.Context, req *http.Request) (net.Conn, error) {
	addr := strings.TrimPrefix(strings.TrimPrefix(hostPort(req), "https://"), "http://")
	c, err := t.dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	if req.URL.Scheme != "https" {
		return c, nil
	}
	conf := &tls.Config{ServerName: req.URL.Hostname(), NextProtos: []string{"http/1.1"}}
	if t.tlsConf != nil {
		conf = t.tlsConf.Clone()
		conf.ServerName = req.URL.Hostname()
	}
	tc := tls.Client(c, conf)
	if err := tc.HandshakeContext(ctx); err != nil {
		c.Close()
		return nil, err
	}
	return tc, nil
}

// RoundTrip implements http.RoundTripper (GET/HEAD without body only).
func (t *undiciTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil && req.Body != http.NoBody {
		return nil, errors.New("undiciTransport: request bodies not supported")
	}
	ctx := req.Context()
	key := hostPort(req)
	head := WriteRequestHead(req)
	for attempt := 0; ; attempt++ {
		ic := t.getIdle(key)
		reused := ic != nil
		if ic == nil {
			c, err := t.dial(ctx, req)
			if err != nil {
				return nil, err
			}
			ic = &idleConn{c: c, br: bufio.NewReaderSize(c, 32<<10)}
		}
		// the context bounds the whole exchange, body included (like an
		// AbortSignal on fetch); stop() is called when the body is closed
		stop := context.AfterFunc(ctx, func() { ic.c.SetDeadline(time.Unix(1, 0)) })
		_, err := io.WriteString(ic.c, head)
		var res *http.Response
		if err == nil {
			res, err = http.ReadResponse(ic.br, req)
		}
		if err != nil {
			stop()
			ic.c.Close()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			// a reused keep-alive socket the server already closed: retry once on a fresh one
			if reused && attempt == 0 {
				continue
			}
			return nil, err
		}
		keep := !res.Close && !strings.EqualFold(res.Header.Get("Connection"), "close")
		res.Body = &pooledBody{rc: res.Body, t: t, key: key, ic: *ic, keep: keep, stop: stop}
		return res, nil
	}
}

type pooledBody struct {
	rc   io.ReadCloser
	t    *undiciTransport
	key  string
	ic   idleConn
	keep bool
	eof  bool
	done bool
	stop func() bool
}

func (b *pooledBody) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	if err == io.EOF {
		b.eof = true
	}
	return n, err
}

func (b *pooledBody) Close() error {
	if b.done {
		return nil
	}
	b.done = true
	err := b.rc.Close()
	// stop() false: the cancellation already fired (deadline poisoned) — never pool
	if b.stop() && b.keep && b.eof && b.ic.br.Buffered() == 0 {
		b.t.putIdle(b.key, b.ic)
	} else {
		b.ic.c.Close()
	}
	return err
}
