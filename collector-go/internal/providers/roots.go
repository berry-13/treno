package providers

// Embedded Mozilla roots, used by crypto/x509 only when the OS has no CA
// store. Node ships its own roots; the Go collector relied on the image's
// /etc/ssl/certs, which node:24-slim lacks, and crash-looped on its first
// HTTPS request in production (2026-12-01). Imported here, in the HTTP
// layer, so every binary that makes requests links it.
import _ "golang.org/x/crypto/x509roots/fallback"
