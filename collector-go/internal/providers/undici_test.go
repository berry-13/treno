package providers

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Raw server: records the exact request head bytes, answers gzip + chunked
// and keep-alive, so header order, decoding and connection reuse are all
// checked against what undici sends (rawHeaders captured from Node 24:
// host, connection, accept, user-agent, accept-language, sec-fetch-mode,
// accept-encoding).
func TestUndiciHeaderOrderAndReuse(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	heads := make(chan string, 8)
	var conns int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			atomic.AddInt32(&conns, 1)
			go func(c net.Conn) {
				defer c.Close()
				br := bufio.NewReader(c)
				for {
					var head strings.Builder
					for {
						line, err := br.ReadString('\n')
						if err != nil {
							return
						}
						head.WriteString(line)
						if line == "\r\n" {
							break
						}
					}
					heads <- head.String()
					var gz bytes.Buffer
					zw := gzip.NewWriter(&gz)
					zw.Write([]byte(`{"ok":"è"}`))
					zw.Close()
					fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Encoding: gzip\r\nEtag: \"x\"\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n", gz.Len())
					c.Write(gz.Bytes())
					fmt.Fprintf(c, "\r\n0\r\n\r\n")
				}
			}(c)
		}
	}()
	url := "http://" + ln.Addr().String() + "/infomobilita/x?a=1"
	for i := 0; i < 2; i++ {
		r := PoliteFetch(url, PoliteOptions{Source: "test-undici", UserAgent: "treno-test/1.0", MinIntervalMs: 1})
		if !r.OK || r.Text != `{"ok":"è"}` || r.Etag.V != `"x"` {
			t.Fatalf("fetch %d: %+v", i, r)
		}
	}
	want := "GET /infomobilita/x?a=1 HTTP/1.1\r\nhost: " + ln.Addr().String() + "\r\nconnection: keep-alive\r\naccept: */*\r\nuser-agent: treno-test/1.0\r\naccept-language: *\r\nsec-fetch-mode: cors\r\naccept-encoding: gzip, deflate\r\n\r\n"
	for i := 0; i < 2; i++ {
		if got := <-heads; got != want {
			t.Fatalf("request head %d:\n%q\nwant\n%q", i, got, want)
		}
	}
	if n := atomic.LoadInt32(&conns); n != 1 {
		t.Fatalf("keep-alive not reused: %d connections", n)
	}
}

func TestSourceSpacingDefaults(t *testing.T) {
	if SourceSpacing(VtSource) != 400 || SourceSpacing(MiaSource) != 400 || SourceSpacing(AtmSource) != 400 {
		t.Fatalf("defaults: vt=%d mia=%d atm=%d", SourceSpacing(VtSource), SourceSpacing(MiaSource), SourceSpacing(AtmSource))
	}
}

func TestUndiciHTTPS(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("[1]"))
	}))
	defer srv.Close()
	tr := newUndiciTransport()
	tr.tlsConf = srv.Client().Transport.(*http.Transport).TLSClientConfig
	c := &http.Client{Transport: tr}
	for i := 0; i < 3; i++ {
		res, err := c.Get(srv.URL + "/mia/train/1")
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if string(b) != "[1]" {
			t.Fatalf("body %q", b)
		}
	}
}

func TestEnvMs(t *testing.T) {
	t.Setenv("X_SPACING", "470")
	if envMs("X_SPACING", 400) != 470 {
		t.Fatal("override")
	}
	t.Setenv("X_SPACING", "abc")
	if envMs("X_SPACING", 400) != 400 {
		t.Fatal("invalid falls back")
	}
	t.Setenv("X_SPACING", "-5")
	if envMs("X_SPACING", 400) != 400 {
		t.Fatal("negative falls back")
	}
}

// The request context bounds the body too: headers then a stalled body must
// time out (jsFetch's AbortSignal.timeout semantics; Codex review on #8).
func TestUndiciContextCoversBody(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		bufio.NewReader(c).ReadString('\n')
		fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\npartial")
		time.Sleep(3 * time.Second)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", "http://"+ln.Addr().String()+"/", nil)
	start := time.Now()
	res, err := (&http.Client{Transport: newUndiciTransport()}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.ReadAll(res.Body)
	res.Body.Close()
	if err == nil {
		t.Fatal("stalled body read succeeded")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("body read not bounded by the context: %v", d)
	}
}
