// Package store ports packages/storage: the raw snapshot store, canonical
// run registry, observation/stop-event/state writers, segment statistics,
// quality flags, rail locations and the ClickHouse mirror.
package store

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/berry-13/treno/collector-go/internal/core"
)

// ClickHouse mirror (storage/clickhouse.ts): env-gated on
// TRENO_CLICKHOUSE_URL, fire-and-forget, batched per table, flushed every
// 30 s or at 5000 rows, failed batches re-queued with capped exponential
// backoff, overflow beyond 100k rows/table dropped (ch:backfill recovers).
// Rows are serialized to their JSONEachRow line at queue time (the Node
// sink holds objects and serializes at flush — same bytes, less heap).
const (
	chFlushInterval = 30 * time.Second
	chFlushRows     = 5000
	chMaxQueued     = 100_000
	chRetryBaseMs   = 5000
	chRetryMaxMs    = 5 * 60_000
)

// ChTables are the only tables queue() accepts.
var ChTables = map[string]bool{
	"train_runs": true, "train_observations": true, "train_stop_events": true, "predictions": true,
	"prediction_outcomes": true, "service_alerts": true, "source_snapshots": true,
}

type retryState struct {
	failures  int
	notBefore int64
}

// CHSink is the mirror. The zero value is disabled.
type CHSink struct {
	mu       sync.Mutex
	endpoint string // base URL without credentials
	user     string
	pass     string
	database string
	settings url.Values        // ch_* / clickhouse_setting_* URL params
	headers  map[string]string // http_header_* URL params
	client   *http.Client
	queues   map[string][]string
	order    []string // table insertion order (Map key order in TS)
	flushing map[string]bool
	retry    map[string]*retryState
	timer    *time.Ticker
	stop     chan struct{}
	// Capture, when set (replay harness), receives every queued row instead
	// of the network.
	Capture func(table, line string)
}

// CH is the process-wide sink (storage/clickhouse.ts `ch`).
var CH = NewCHSink(os.Getenv("TRENO_CLICKHOUSE_URL"))

// NewCHSink builds a sink for rawURL ("" = disabled).
func NewCHSink(rawURL string) *CHSink {
	s := &CHSink{queues: map[string][]string{}, flushing: map[string]bool{}, retry: map[string]*retryState{}}
	if rawURL == "" {
		return s
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		core.Warn("ch: invalid TRENO_CLICKHOUSE_URL", core.F("error", err.Error()))
		return s
	}
	// same URL conventions as @clickhouse/client createClient({url}):
	// user:pass@, /database, ?ch_<setting>= / clickhouse_setting_<setting>=,
	// ?http_header_<name>=
	s.user = "default"
	if u.User != nil {
		if n := u.User.Username(); n != "" {
			s.user = n
		}
		s.pass, _ = u.User.Password()
		u.User = nil
	}
	s.settings = url.Values{}
	s.headers = map[string]string{}
	for k, vs := range u.Query() {
		v := vs[len(vs)-1]
		switch {
		case strings.HasPrefix(k, "clickhouse_setting_"):
			s.settings.Set(k[len("clickhouse_setting_"):], v)
		case strings.HasPrefix(k, "ch_"):
			s.settings.Set(k[3:], v)
		case strings.HasPrefix(k, "http_header_"):
			s.headers[k[len("http_header_"):]] = v
		}
	}
	if p := strings.Trim(u.Path, "/"); p != "" {
		s.database = p
	}
	u.Path = "/"
	u.RawQuery = ""
	s.endpoint = u.String()
	s.client = &http.Client{
		Timeout: 30 * time.Second, // request_timeout
		Transport: &http.Transport{
			DialContext:     (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
			IdleConnTimeout: 4 * time.Second, // idle_socket_ttl: drop before the server's 10 s
		},
	}
	return s
}

// Enabled reports whether rows are mirrored (or captured).
func (s *CHSink) Enabled() bool { return s.client != nil || s.Capture != nil }

// Queue enqueues one row (an ordered object whose epoch columns are already
// ISO strings). Never fails.
func (s *CHSink) Queue(table string, row core.Obj) {
	if !s.Enabled() || !ChTables[table] {
		return
	}
	line := core.Stringify(row)
	if s.Capture != nil {
		s.Capture(table, line)
		return
	}
	s.mu.Lock()
	q, ok := s.queues[table]
	if !ok {
		s.order = append(s.order, table)
	}
	q = append(q, line)
	s.queues[table] = q
	if s.timer == nil {
		s.timer = time.NewTicker(chFlushInterval)
		s.stop = make(chan struct{})
		go func(t *time.Ticker, stop chan struct{}) {
			for {
				select {
				case <-t.C:
					s.Flush("")
				case <-stop:
					return
				}
			}
		}(s.timer, s.stop)
	}
	trigger := len(q) >= chFlushRows && s.retry[table] == nil
	s.mu.Unlock()
	if trigger {
		go s.Flush(table)
	}
}

// Flush flushes all tables (table == "") or one.
func (s *CHSink) Flush(table string) {
	if s.client == nil {
		return
	}
	s.mu.Lock()
	var tables []string
	if table != "" && ChTables[table] {
		tables = []string{table}
	} else {
		tables = append(tables, s.order...)
	}
	s.mu.Unlock()
	for _, t := range tables {
		now := core.Now()
		s.mu.Lock()
		q := s.queues[t]
		r := s.retry[t]
		if len(q) == 0 || s.flushing[t] || (r != nil && now < r.notBefore) {
			s.mu.Unlock()
			continue
		}
		rows := q
		s.queues[t] = nil
		s.flushing[t] = true
		s.mu.Unlock()

		err := s.insert(t, rows)

		s.mu.Lock()
		if err == nil {
			delete(s.retry, t)
		} else {
			failures := 1
			if r != nil {
				failures = r.failures + 1
			}
			delay := int64(chRetryBaseMs) << (failures - 1)
			if failures > 20 || delay > chRetryMaxMs {
				delay = chRetryMaxMs
			}
			s.retry[t] = &retryState{failures: failures, notBefore: core.Now() + delay}
			merged := append(rows, s.queues[t]...)
			dropped := 0
			if len(merged) > chMaxQueued {
				dropped = len(merged) - chMaxQueued
				merged = merged[dropped:]
			}
			s.queues[t] = merged
			core.Warn("ch flush failed; batch re-queued", core.F("table", t), core.F("rows", float64(len(rows))), core.F("failures", float64(failures)), core.F("retryInMs", float64(delay)), core.F("dropped", float64(dropped)), core.F("error", "Error: "+err.Error()))
		}
		delete(s.flushing, t)
		s.mu.Unlock()
	}
}

// insert POSTs one JSONEachRow batch (plain synchronous insert, like the TS
// client call; date_time_input_format=best_effort for the ISO 'Z' suffix).
func (s *CHSink) insert(table string, rows []string) error {
	if len(rows) == 0 {
		return nil
	}
	q := url.Values{}
	for k, v := range s.settings {
		q[k] = v
	}
	q.Set("query", "INSERT INTO "+table+" FORMAT JSONEachRow")
	q.Set("date_time_input_format", "best_effort")
	if s.database != "" {
		q.Set("database", s.database)
	}
	var body bytes.Buffer
	for _, r := range rows {
		body.WriteString(r)
		body.WriteByte('\n')
	}
	req, err := http.NewRequest("POST", s.endpoint+"?"+q.Encode(), &body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-ndjson")
	req.SetBasicAuth(s.user, s.pass)
	for k, v := range s.headers {
		req.Header.Set(k, v)
	}
	res, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	msg, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
	if res.StatusCode != 200 {
		return fmt.Errorf("HTTP %d: %s", res.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}

// Close stops the timer and drains the queue (the Node collector exits
// without flushing; flushing here only ever loses less mirror lag). It waits
// for inserts already in flight, then flushes what queued up behind them,
// giving up after closeDeadline (a dead server must not block shutdown).
func (s *CHSink) Close() {
	s.mu.Lock()
	s.retry = map[string]*retryState{}
	if s.timer != nil {
		s.timer.Stop()
		close(s.stop)
		s.timer = nil
	}
	s.mu.Unlock()
	if s.client == nil {
		return
	}
	deadline := time.Now().Add(closeDeadline)
	for {
		s.Flush("")
		s.mu.Lock()
		busy, pending := false, false
		for t, q := range s.queues {
			if s.flushing[t] {
				busy = true
			}
			if len(q) > 0 && s.retry[t] == nil {
				pending = true
			}
		}
		s.mu.Unlock()
		if (!busy && !pending) || time.Now().After(deadline) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// closeDeadline bounds Close: one request timeout plus margin.
var closeDeadline = 35 * time.Second

// QueuedRows reports the queue depth per table (diagnostics).
func (s *CHSink) QueuedRows() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, q := range s.queues {
		n += len(q)
	}
	return n
}

// D maps epoch ms to the ClickHouse DateTime64 value JSON.stringify(new Date(ms)) gives.
func D(ms core.NullF) any {
	if !ms.Valid {
		return nil
	}
	return core.ISO(ms.V)
}

// DN is D for a plain number.
func DN(ms float64) string { return core.ISO(ms) }
