// Package selfcheck verifies, inside the shipped image, the runtime
// assumptions the offline replay/stub tests cannot see: a usable set of TLS
// roots for every HTTPS host the collector talks to, Europe/Rome timezone
// data, and (online mode) DNS + a real HTTPS GET.
//
//	treno-collector --selfcheck          offline: roots + tzdata
//	treno-collector --selfcheck=online   also resolves and fetches TRENO_GTFS_URL
//
// Why: production crash-looped on 2026-12-01 because the image had no
// /etc/ssl/certs; Node ships its own Mozilla roots, Go uses the system's.
// The binary now embeds golang.org/x/crypto/x509roots/fallback (used only
// when the system has no roots), and this check proves it in CI.
package selfcheck

import (
	"context"
	"crypto/x509"
	"embed"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/berry-13/treno/collector-go/internal/providers"

	_ "golang.org/x/crypto/x509roots/fallback" // also linked via internal/providers/roots.go
)

// chains/*.pem are the certificate chains (leaf + intermediates) the real
// servers presented, captured with `openssl s_client -showcerts` at
// chains/CAPTURED_AT. Verifying them offline at that instant exercises the
// same root lookup a live handshake does.
//
//go:embed chains
var chains embed.FS

// Result of one check.
type Result struct {
	Name string
	Err  error
}

func capturedAt() (time.Time, error) {
	b, err := chains.ReadFile("chains/CAPTURED_AT")
	if err != nil {
		return time.Time{}, err
	}
	return time.Parse(time.RFC3339, strings.TrimSpace(string(b)))
}

// VerifyChain verifies one captured chain against the process's default
// roots (system pool, or the embedded fallback when the system has none).
func VerifyChain(host string, pemBytes []byte, at time.Time) error {
	var certs []*x509.Certificate
	for rest := pemBytes; ; {
		var blk *pem.Block
		blk, rest = pem.Decode(rest)
		if blk == nil {
			break
		}
		c, err := x509.ParseCertificate(blk.Bytes)
		if err != nil {
			return err
		}
		certs = append(certs, c)
	}
	if len(certs) == 0 {
		return fmt.Errorf("no certificates")
	}
	inter := x509.NewCertPool()
	for _, c := range certs[1:] {
		inter.AddCert(c)
	}
	_, err := certs[0].Verify(x509.VerifyOptions{DNSName: host, Intermediates: inter, CurrentTime: at})
	return err
}

// Offline runs the image-independent checks.
func Offline() []Result {
	var out []Result
	at, err := capturedAt()
	if err != nil {
		return []Result{{"chains", err}}
	}
	ents, _ := chains.ReadDir("chains")
	var names []string
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".pem") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	for _, n := range names {
		b, _ := chains.ReadFile("chains/" + n)
		host := strings.TrimSuffix(n, ".pem")
		out = append(out, Result{"tls roots: " + host, VerifyChain(host, b, at)})
	}
	// tzdata: Europe/Rome must resolve without /usr/share/zoneinfo
	// (core imports time/tzdata) and give the right DST offsets.
	loc, err := time.LoadLocation("Europe/Rome")
	if err == nil {
		_, w := time.Date(2026, 1, 15, 12, 0, 0, 0, loc).Zone()
		_, s := time.Date(2026, 7, 15, 12, 0, 0, 0, loc).Zone()
		if w != 3600 || s != 7200 {
			err = fmt.Errorf("Europe/Rome offsets %d/%d, want 3600/7200", w, s)
		}
	}
	out = append(out, Result{"tzdata Europe/Rome", err})
	return out
}

// Online fetches url (DNS + TCP + TLS + HTTP) with the collector's own HTTP
// client (the one that failed in production) and reads the first bytes.
func Online(url, ua string) Result {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", url, nil)
	req.Header.Set("Accept", "application/zip, */*")
	req.Header.Set("User-Agent", ua)
	res, err := providers.Client.Do(req)
	if err == nil {
		defer res.Body.Close()
		_, err = io.CopyN(io.Discard, res.Body, 1024)
		if err == io.EOF {
			err = nil
		}
		if err == nil && (res.StatusCode < 200 || res.StatusCode > 299) {
			err = fmt.Errorf("HTTP %d", res.StatusCode)
		}
	}
	return Result{"online GET " + url, err}
}

// systemCAFiles reports which OS CA bundle locations exist (Go's Linux
// search list, plus SSL_CERT_FILE / SSL_CERT_DIR overrides). "none" means
// the embedded fallback roots are what TLS verification uses.
func systemCAFiles() string {
	var found []string
	cands := []string{"/etc/ssl/certs/ca-certificates.crt", "/etc/pki/tls/certs/ca-bundle.crt", "/etc/ssl/ca-bundle.pem", "/etc/pki/tls/cacert.pem", "/etc/ssl/cert.pem"}
	if f := os.Getenv("SSL_CERT_FILE"); f != "" {
		cands = []string{f}
	}
	for _, f := range cands {
		if st, err := os.Stat(f); err == nil && st.Size() > 0 {
			found = append(found, f)
		}
	}
	if len(found) == 0 {
		return "none (using embedded x509roots/fallback)"
	}
	return strings.Join(found, ", ")
}

// Main prints results and returns the process exit code.
func Main(mode, gtfsURL, ua string) int {
	results := Offline()
	if mode == "online" {
		results = append(results, Online(gtfsURL, ua))
	}
	pool, perr := x509.SystemCertPool() // system roots, or the fallback when there are none
	n := 0
	if perr == nil && pool != nil {
		n = len(pool.Subjects()) //nolint:staticcheck // count only
	}
	fmt.Fprintf(os.Stdout, "selfcheck: %d trusted roots; system CA files: %s\n", n, systemCAFiles())
	code := 0
	for _, r := range results {
		if r.Err != nil {
			code = 1
			fmt.Fprintf(os.Stdout, "FAIL %s: %v\n", r.Name, r.Err)
		} else {
			fmt.Fprintf(os.Stdout, "ok   %s\n", r.Name)
		}
	}
	return code
}
