package collector

import (
	"context"
	"io"
	"net/http"
	"time"

	"github.com/berry-13/treno/collector-go/internal/core"
	"github.com/berry-13/treno/collector-go/internal/providers"
)

// fetchResp is the slice of a WHATWG Response the context modules use.
type fetchResp struct {
	ok     bool
	status float64
	body   string
}

// plainClient serves the ungated fetch() calls (weather, ARPA, ESPN, probes).
var plainClient = &http.Client{Transport: &http.Transport{IdleConnTimeout: 4 * time.Second, DisableCompression: true}}

// jsFetch is a bare fetch(url, {headers, signal: AbortSignal.timeout(ms)}).
// Must be called with the event lock held; the network wait releases it.
// ua "" reproduces undici's default user-agent ("node").
func jsFetch(c *Collector, url string, headers map[string]string, timeoutMs int64) (resp fetchResp, err error) {
	c.blocking(func() {
		ctx := context.Background()
		var cancel context.CancelFunc = func() {}
		if timeoutMs > 0 {
			ctx, cancel = context.WithTimeout(ctx, time.Duration(timeoutMs)*time.Millisecond)
		}
		defer cancel()
		req, e := http.NewRequestWithContext(ctx, "GET", core.RewriteURL(url), nil)
		if e != nil {
			err = e
			return
		}
		req.Header.Set("Accept", "*/*")
		req.Header.Set("User-Agent", "node")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		req.Header.Set("Accept-Language", "*")
		req.Header.Set("Sec-Fetch-Mode", "cors")
		req.Header.Set("Accept-Encoding", "gzip, deflate")
		res, e := plainClient.Do(req)
		if e != nil {
			err = e
			return
		}
		defer res.Body.Close()
		b, e := providers.DecodeBody(res)
		if e != nil {
			err = e
			return
		}
		resp = fetchResp{ok: res.StatusCode >= 200 && res.StatusCode <= 299, status: float64(res.StatusCode), body: providers.TextDecode(b)}
	})
	return
}

var _ = io.EOF
