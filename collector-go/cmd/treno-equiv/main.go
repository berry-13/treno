// treno-equiv is the Go half of the Node-vs-Go equivalence tooling (not
// shipped in the image). See collector-go/equiv/README.md.
//
//	treno-equiv parse <dir>...             parse archived payloads, one JSON line per file
//	treno-equiv replay <trace> <dataDir>   deterministic replay (see equiv/README.md)
package main

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/klauspost/compress/zstd"

	"github.com/berry-13/treno/collector-go/internal/collector"
	"github.com/berry-13/treno/collector-go/internal/core"
	"github.com/berry-13/treno/collector-go/internal/gtfs"
	"github.com/berry-13/treno/collector-go/internal/providers"
)

var zdec, _ = zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))

var vtName = regexp.MustCompile(`^(.*)_([^_]+)_(\d+)_(\d+)\.json\.zst$`)

func readZst(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		panic(err)
	}
	out, err := zdec.DecodeAll(b, nil)
	if err != nil {
		panic(err)
	}
	return string(out) // Buffer.toString('utf8') == TextDecode minus BOM handling
}

func parseCmd(dirs []string) {
	w := bufio.NewWriterSize(os.Stdout, 1<<20)
	defer w.Flush()
	for _, dir := range dirs {
		ents, _ := os.ReadDir(dir)
		var files []string
		for _, e := range ents {
			if strings.HasSuffix(e.Name(), ".json.zst") {
				files = append(files, e.Name())
			}
		}
		sort.Strings(files)
		for _, f := range files {
			raw := providers.TextDecodeNoBOM([]byte(readZst(filepath.Join(dir, f))))
			out := core.Obj{{K: "file", V: filepath.Base(dir) + "/" + f}}
			var snap *providers.Snapshot
			var err error
			isMia := strings.HasPrefix(f, "train_")
			if isMia {
				snap, err = providers.ParseMiaTrain(raw)
			} else {
				m := vtName.FindStringSubmatch(f)
				ref := providers.VtTrainRef{TrainNumber: m[1], OriginCode: m[2], DepartureEpochMs: core.StringToNumber(m[3])}
				snap, err = providers.ParseVtTrain(raw, ref)
			}
			if err != nil {
				out = append(out, core.KV{K: "err", V: err.Error()})
			} else {
				if snap == nil {
					out = append(out, core.KV{K: "snap", V: nil}, core.KV{K: "rel", V: ""})
				} else if isMia {
					out = append(out, core.KV{K: "snap", V: snap.JSON()}, core.KV{K: "rel", V: providers.MiaRelevantHash(snap)})
				} else {
					out = append(out, core.KV{K: "snap", V: snap.JSON()}, core.KV{K: "rel", V: providers.VtRelevantHash(snap)})
				}
			}
			fmt.Fprintln(w, core.Stringify(out))
		}
	}
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: treno-equiv parse <dir>... | replay <trace.jsonl> <dataDir> <outDir>")
		os.Exit(2)
	}
	switch os.Args[1] {
	case "parse":
		parseCmd(os.Args[2:])
		stopProfile()
	case "replay":
		collector.ReplayMain(os.Args[2:])
	case "loadgtfs":
		// TRENO_DATA_DIR=<dir> treno-equiv loadgtfs: open/create the DB and load
		// <dir>/gtfs/trenord_gtfs.zip exactly like collector startup (no download
		// when the zip is fresh).
		cfg := core.LoadConfig()
		db, err := gtfs.OpenTrenoDb(cfg)
		if err != nil {
			panic(err)
		}
		if err := gtfs.EnsureScheduleLoaded(cfg, db); err != nil {
			panic(err)
		}
		_ = db.Close()
	default:
		fmt.Fprintln(os.Stderr, "unknown command")
		os.Exit(2)
	}
}
