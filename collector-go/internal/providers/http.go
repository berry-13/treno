// Package providers ports packages/providers: the polite HTTP layer with its
// per-source gate, and the MIA / ViaggiaTreno / ATM adapters.
package providers

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/berry-13/treno/collector-go/internal/core"
)

// FetchResult is http.ts FetchResult.
type FetchResult struct {
	OK           bool
	Status       float64
	Text         string
	Etag         core.NullS
	LastModified core.NullS
	LatencyMs    float64
	Error        core.NullS
}

// PoliteOptions is http.ts PoliteOptions.
type PoliteOptions struct {
	Source        string
	UserAgent     string
	TimeoutMs     int64
	Retries       int
	ExtraHeaders  map[string]string
	MinIntervalMs int64
	// Pre is a waiter already queued for the first attempt (see Enqueue).
	Pre *Waiter
}

const maxConcurrency = 2

// Waiter is a request parked in the per-source gate.
type Waiter struct {
	source        string
	minIntervalMs int64
	admit         chan struct{}
}

type gateState struct {
	lastReqAt int64
	inflight  int
	waiters   []*Waiter
	wake      *time.Timer
}

var (
	gateMu sync.Mutex
	gates  = map[string]*gateState{}
)

func gs(source string) *gateState {
	g := gates[source]
	if g == nil {
		g = &gateState{}
		gates[source] = g
	}
	return g
}

// gate parks the caller FIFO per source until concurrency (≤2 in flight)
// and spacing (minInterval since the previous admission) allow — the same
// algorithm as http.ts gate()/pump(): a queued request costs a parked
// goroutine, no polling.
// Enqueue parks a request FIFO in source's gate and returns at once; the
// caller later blocks in Wait. Splitting the two lets the poller queue
// requests in the same order the TS event loop does.
func Enqueue(source string, minIntervalMs int64) *Waiter {
	w := &Waiter{source: source, minIntervalMs: minIntervalMs, admit: make(chan struct{})}
	gateMu.Lock()
	g := gs(source)
	g.waiters = append(g.waiters, w)
	pump(source, g)
	gateMu.Unlock()
	return w
}

// Wait blocks until the gate admits w.
func (w *Waiter) Wait() { <-w.admit }

func gate(source string, minIntervalMs int64) { Enqueue(source, minIntervalMs).Wait() }

// pump runs with gateMu held.
func pump(source string, g *gateState) {
	if g.wake != nil {
		return
	}
	for len(g.waiters) > 0 {
		if g.inflight >= maxConcurrency {
			return
		}
		now := core.Now()
		waitMs := g.lastReqAt + g.waiters[0].minIntervalMs - now
		if waitMs > 0 {
			g.wake = time.AfterFunc(time.Duration(waitMs)*time.Millisecond, func() {
				gateMu.Lock()
				g.wake = nil
				pump(source, g)
				gateMu.Unlock()
			})
			return
		}
		w := g.waiters[0]
		g.waiters = g.waiters[1:]
		g.inflight++
		g.lastReqAt = now
		close(w.admit)
	}
}

func release(source string) {
	gateMu.Lock()
	g := gs(source)
	if g.inflight > 0 {
		g.inflight--
	}
	pump(source, g)
	gateMu.Unlock()
}

// GateQueueDepth is http.ts gateQueueDepth (sources with waiters only).
func GateQueueDepth() core.Obj {
	gateMu.Lock()
	defer gateMu.Unlock()
	out := core.Obj{}
	for _, s := range gateOrder() {
		if n := len(gates[s].waiters); n > 0 {
			out = append(out, core.KV{K: s, V: float64(n)})
		}
	}
	return out
}

func gateOrder() []string {
	// Map iteration order in JS is insertion order; sources are few and
	// fixed, so a stable alphabetical order is equivalent for logging.
	keys := make([]string, 0, len(gates))
	for k := range gates {
		keys = append(keys, k)
	}
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return keys
}

// Client is shared: keep-alive like undici's global dispatcher.
var Client = &http.Client{
	Transport: &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		DialContext:         (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     4 * time.Second, // undici keepAliveTimeout default
		DisableCompression:  true,            // we send undici's accept-encoding and decode ourselves
		ForceAttemptHTTP2:   false,           // undici fetch speaks HTTP/1.1
	},
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 20 { // redirect: 'follow' (undici limit 20)
			return errors.New("redirect count exceeded")
		}
		return nil
	},
}

func setHeaders(h http.Header, accept, ua string, extra map[string]string) {
	// undici's fetch sends: accept, user-agent, accept-language: *,
	// sec-fetch-mode: cors, accept-encoding: gzip, deflate
	h.Set("Accept", accept)
	h.Set("User-Agent", ua)
	for k, v := range extra {
		h.Set(k, v)
	}
	if h.Get("Accept-Language") == "" {
		h.Set("Accept-Language", "*")
	}
	h.Set("Sec-Fetch-Mode", "cors")
	h.Set("Accept-Encoding", "gzip, deflate")
}

func DecodeBody(res *http.Response) ([]byte, error) {
	var r io.Reader = res.Body
	switch strings.ToLower(strings.TrimSpace(res.Header.Get("Content-Encoding"))) {
	case "gzip", "x-gzip":
		gz, err := gzip.NewReader(res.Body)
		if err != nil {
			return nil, err
		}
		defer gz.Close()
		r = gz
	case "deflate":
		b, err := io.ReadAll(res.Body)
		if err != nil {
			return nil, err
		}
		// zlib-wrapped per spec; raw deflate tolerated like undici
		if zr, err := newZlib(b); err == nil {
			return io.ReadAll(zr)
		}
		return io.ReadAll(flate.NewReader(bytes.NewReader(b)))
	}
	return io.ReadAll(r)
}

// TextDecode is Response.text(): UTF-8, BOM stripped, invalid → U+FFFD.
func TextDecode(b []byte) string {
	b = bytes.TrimPrefix(b, []byte{0xEF, 0xBB, 0xBF})
	if utf8.Valid(b) {
		return string(b)
	}
	return strings.ToValidUTF8(string(b), "�")
}

func sleepMs(ms float64) { time.Sleep(time.Duration(ms * float64(time.Millisecond))) }

// PoliteFetch is http.ts politeFetch.
func PoliteFetch(url string, o PoliteOptions) FetchResult {
	timeout := o.TimeoutMs
	if timeout == 0 {
		timeout = 15000
	}
	retries := o.Retries
	if retries == 0 {
		retries = 2
	}
	if retries < 0 {
		retries = 0
	}
	minInterval := o.MinIntervalMs
	if minInterval == 0 {
		minInterval = 400
	}
	attempt := 0
	pre := o.Pre
	for {
		if pre != nil {
			pre.Wait()
			pre = nil
		} else {
			gate(o.Source, minInterval)
		}
		started := core.Now()
		ctx, cancel := context.WithCancel(context.Background())
		timer := time.AfterFunc(time.Duration(timeout)*time.Millisecond, cancel)
		req, _ := http.NewRequestWithContext(ctx, "GET", core.RewriteURL(url), nil)
		setHeaders(req.Header, "*/*", o.UserAgent, o.ExtraHeaders)
		res, err := Client.Do(req)
		timer.Stop() // like clearTimeout after headers: the body read is unbounded
		release(o.Source)
		latency := float64(core.Now() - started)
		if err == nil {
			body, rerr := DecodeBody(res)
			res.Body.Close()
			cancel()
			if rerr != nil {
				err = rerr
			} else {
				status := float64(res.StatusCode)
				if res.StatusCode >= 500 && attempt < retries {
					attempt++
					sleepMs(float64(1000*attempt*attempt) + float64(core.Now()%997)*0.5)
					continue
				}
				ok := res.StatusCode >= 200 && res.StatusCode <= 299
				r := FetchResult{OK: ok, Status: status, Text: TextDecode(body), LatencyMs: latency}
				if v := res.Header.Values("Etag"); len(v) > 0 {
					r.Etag = core.S(strings.Join(v, ", "))
				}
				if v := res.Header.Values("Last-Modified"); len(v) > 0 {
					r.LastModified = core.S(strings.Join(v, ", "))
				}
				if !ok {
					r.Error = core.S("HTTP " + core.FormatNumber(status))
				}
				return r
			}
		}
		cancel()
		if attempt < retries {
			attempt++
			sleepMs(float64(1000*attempt*attempt) + float64(core.Now()%997)*0.5)
			continue
		}
		msg := fetchErrString(err, ctx)
		core.Warn("http: request failed", core.F("source", o.Source), core.F("url", url), core.F("error", msg))
		return FetchResult{OK: false, Status: 0, Text: "", LatencyMs: latency, Error: core.S(msg)}
	}
}

// fetchErrString approximates String(e) for undici failures.
func fetchErrString(err error, ctx context.Context) string {
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return "AbortError: This operation was aborted"
	}
	return "TypeError: fetch failed"
}

// PoliteFetchBytes is http.ts politeFetchBytes.
func PoliteFetchBytes(url string, o PoliteOptions) (ok bool, status float64, body []byte, errS core.NullS) {
	timeout := o.TimeoutMs
	if timeout == 0 {
		timeout = 60000
	}
	retries := o.Retries
	if retries == 0 {
		retries = 1
	}
	minInterval := o.MinIntervalMs
	if minInterval == 0 {
		minInterval = 1000
	}
	attempt := 0
	for {
		gate(o.Source, minInterval)
		ctx, cancel := context.WithCancel(context.Background())
		timer := time.AfterFunc(time.Duration(timeout)*time.Millisecond, cancel)
		req, _ := http.NewRequestWithContext(ctx, "GET", core.RewriteURL(url), nil)
		setHeaders(req.Header, "application/zip, */*", o.UserAgent, o.ExtraHeaders)
		res, err := Client.Do(req)
		timer.Stop()
		release(o.Source)
		if err == nil {
			if res.StatusCode >= 500 && attempt < retries {
				res.Body.Close()
				cancel()
				attempt++
				sleepMs(float64(1000 * attempt * attempt))
				continue
			}
			if res.StatusCode < 200 || res.StatusCode > 299 {
				res.Body.Close()
				cancel()
				return false, float64(res.StatusCode), nil, core.S("HTTP " + core.FormatNumber(float64(res.StatusCode)))
			}
			b, rerr := DecodeBody(res)
			res.Body.Close()
			cancel()
			if rerr == nil {
				return true, float64(res.StatusCode), b, core.NullS{}
			}
			err = rerr
		}
		cancel()
		if attempt < retries {
			attempt++
			sleepMs(float64(1000 * attempt * attempt))
			continue
		}
		return false, 0, nil, core.S(fetchErrString(err, ctx))
	}
}

// TextDecodeNoBOM is Buffer.toString('utf8'): invalid → U+FFFD, BOM kept.
func TextDecodeNoBOM(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	return strings.ToValidUTF8(string(b), "�")
}
