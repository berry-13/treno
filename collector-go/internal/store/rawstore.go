package store

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/klauspost/compress/zstd"

	"github.com/berry-13/treno/collector-go/internal/core"
)

// PutSnapshotArgs is rawStore.ts PutSnapshotArgs.
type PutSnapshotArgs struct {
	Source, EntityKey string
	FetchedAt         float64
	HTTPStatus        float64
	Etag              core.NullS
	LastModified      core.NullS
	PayloadJSON       string
	RelevantHash      core.NullS
	ParserVersion     string
	Error             core.NullS
}

// SnapshotInfo is rawStore.ts SnapshotInfo.
type SnapshotInfo struct {
	ID           int64
	PayloadHash  string
	RelevantHash core.NullS
	Changed      bool
	Bytes        core.NullF
	Path         core.NullS
}

var (
	zencOnce sync.Once
	zenc     *zstd.Encoder
)

// encoder: no checksum, content size in header (like zstdCompressSync), but
// SpeedBetterCompression: on the archived payloads it writes ~4 % fewer bytes
// than Node's libzstd level 3 (klauspost SpeedDefault was +0.8 %).
func encoder() *zstd.Encoder {
	zencOnce.Do(func() {
		var err error
		zenc, err = zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedBetterCompression), zstd.WithEncoderCRC(false), zstd.WithEncoderConcurrency(1))
		if err != nil {
			panic(err)
		}
	})
	return zenc
}

// SafeName is rawStore.ts safeName: /[^a-zA-Z0-9_.-]/g → '_' per UTF-16 unit, cut at 120.
func SafeName(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r < 0x80 && ((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '.' || r == '-'):
			b.WriteRune(r)
		case r >= 0x10000:
			b.WriteString("__")
		default:
			b.WriteByte('_')
		}
	}
	out := b.String()
	if len(out) > 120 {
		out = out[:120]
	}
	return out
}

func partitionPath(dataDir, source string, fetchedAt float64, entityKey string) string {
	iso := core.ISO(fetchedAt)
	p := filepath.Join(dataDir, "raw", source, iso[0:4], iso[5:7], iso[8:10])
	_ = os.MkdirAll(p, 0o755)
	return filepath.Join(p, SafeName(entityKey)+"_"+core.FormatNumber(fetchedAt)+".json.zst")
}

// PutSnapshot is rawStore.ts putSnapshot. Caller holds the DB lock.
func PutSnapshot(db *core.DB, dataDir string, a PutSnapshotArgs) SnapshotInfo {
	sum := sha256.Sum256([]byte(a.PayloadJSON))
	payloadHash := hex.EncodeToString(sum[:])
	prev := db.Get("SELECT id, payload_hash, path FROM source_snapshots WHERE source=? AND entity_key=? ORDER BY fetched_at DESC, id DESC LIMIT 1", a.Source, a.EntityKey)
	changed := prev == nil || prev.S("payload_hash").V != payloadHash
	var rel core.NullS
	var nbytes core.NullF
	if changed && len(a.PayloadJSON) > 0 {
		abs := partitionPath(dataDir, a.Source, a.FetchedAt, a.EntityKey)
		comp := encoder().EncodeAll([]byte(a.PayloadJSON), nil)
		if err := os.WriteFile(abs, comp, 0o644); err != nil {
			panic(err) // writeFileSync throws into the poll's catch
		}
		nbytes = core.F64(float64(len(comp)))
		// relPath: abs.slice(dataDir.length + 1), verbatim
		if len(abs) > len(dataDir) {
			rel = core.S(abs[len(dataDir)+1:])
		} else {
			rel = core.S("")
		}
	}
	changedN := 0.0
	if changed {
		changedN = 1
	}
	res := db.Run("INSERT INTO source_snapshots(source, entity_key, fetched_at, http_status, etag, last_modified, payload_hash, relevant_hash, changed, codec, bytes, path, parser_version, error) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
		a.Source, a.EntityKey, a.FetchedAt, a.HTTPStatus, a.Etag, a.LastModified, payloadHash, a.RelevantHash, changedN, "zstd", nbytes, rel, a.ParserVersion, a.Error)
	CH.Queue("source_snapshots", core.Obj{
		{K: "fetched_at", V: DN(a.FetchedAt)}, {K: "source", V: a.Source}, {K: "entity_key", V: a.EntityKey},
		{K: "http_status", V: a.HTTPStatus}, {K: "etag", V: a.Etag}, {K: "last_modified", V: a.LastModified},
		{K: "payload_hash", V: payloadHash}, {K: "relevant_hash", V: a.RelevantHash}, {K: "changed", V: changedN},
		{K: "codec", V: "zstd"}, {K: "bytes", V: nbytes}, {K: "path", V: rel}, {K: "parser_version", V: a.ParserVersion},
		{K: "error", V: a.Error},
	})
	return SnapshotInfo{ID: res.LastInsertID, PayloadHash: payloadHash, RelevantHash: a.RelevantHash, Changed: changed, Bytes: nbytes, Path: rel}
}
