package core

import (
	"os"
	"strings"
)

// replayUpstream (TRENO_REPLAY_UPSTREAM, test-only) points every outbound
// request at the local replay stub: "https://host/p?q" becomes
// "<upstream>/https/host/p?q". equiv/node-replay-preload.mjs applies the same
// mapping to the Node collector's fetch(), so both see identical responses.
var replayUpstream = strings.TrimRight(os.Getenv("TRENO_REPLAY_UPSTREAM"), "/")

// RewriteURL applies the replay mapping (identity in production).
func RewriteURL(u string) string {
	if replayUpstream == "" {
		return u
	}
	scheme, rest, ok := strings.Cut(u, "://")
	if !ok {
		return u
	}
	return replayUpstream + "/" + scheme + "/" + rest
}
