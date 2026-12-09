package admission

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

// TelemetryRecord is a privacy-stripped, CSAM-free observation emitted to the
// optional offline training/analytics sink.
type TelemetryRecord struct {
	ObservedAt    string `json:"observed_at"`
	Stage         string `json:"stage"`
	Outcome       string `json:"outcome"`
	Reason        string `json:"reason"`
	InfoHash      string `json:"info_hash"`
	Name          string `json:"name"`
	Size          int64  `json:"size"`
	FilesCount    int    `json:"files_count"`
	PrimaryExt    string `json:"primary_ext,omitempty"`
	ContentType   string `json:"content_type,omitempty"`
	MappedSource  string `json:"mapped_source,omitempty"`
	MappedID      string `json:"mapped_id,omitempty"`
}

// TelemetryTap asynchronously writes bounded JSONL observations without ever
// blocking live admission. Dropping newest records on backpressure or disk cap
// is intentional so external analytics cannot impact indexing availability.
type TelemetryTap struct {
	dir      string
	maxBytes int64
	metrics  *Metrics
	ch       chan TelemetryRecord
	done     chan struct{}
	closed   atomic.Bool
	wg       sync.WaitGroup
}

// NewTelemetryTap starts a background writer when dir != ""; returns nil if disabled.
func NewTelemetryTap(dir string, maxBytes int64, metrics *Metrics) *TelemetryTap {
	if dir == "" {
		return nil
	}
	if maxBytes <= 0 {
		maxBytes = 2 * 1024 * 1024 * 1024
	}
	t := &TelemetryTap{
		dir:      dir,
		maxBytes: maxBytes,
		metrics:  metrics,
		ch:       make(chan TelemetryRecord, 4096),
		done:     make(chan struct{}),
	}
	t.wg.Add(1)
	go t.run()
	return t
}

// Emit enqueues rec non-blockingly. Never call for private or CSAM-flagged hashes.
func (t *TelemetryTap) Emit(rec TelemetryRecord) {
	if t == nil || t.closed.Load() {
		return
	}
	if rec.ObservedAt == "" {
		rec.ObservedAt = time.Now().UTC().Format(time.RFC3339)
	}
	select {
	case t.ch <- rec:
	default:
		t.metrics.ObserveTapDropped()
	}
}

func (t *TelemetryTap) Close() {
	if t == nil || !t.closed.CompareAndSwap(false, true) {
		return
	}
	close(t.done)
	t.wg.Wait()
}

func (t *TelemetryTap) run() {
	defer t.wg.Done()
	if err := os.MkdirAll(t.dir, 0o750); err != nil {
		return
	}
	var (
		f          *os.File
		curDay     string
		bytesTotal int64
	)
	// Account for existing files in sink directory so restarts respect maxBytes.
	if entries, err := os.ReadDir(t.dir); err == nil {
		for _, e := range entries {
			if info, ierr := e.Info(); ierr == nil && !info.IsDir() {
				bytesTotal += info.Size()
			}
		}
	}
	defer func() {
		if f != nil {
			_ = f.Close()
		}
	}()

	writeRec := func(rec TelemetryRecord) {
		raw, err := json.Marshal(rec)
		if err != nil {
			t.metrics.ObserveTapDropped()
			return
		}
		raw = append(raw, '\n')
		if bytesTotal+int64(len(raw)) > t.maxBytes {
			t.metrics.ObserveTapDropped()
			return
		}
		day := time.Now().UTC().Format("2006-01-02")
		if f == nil || day != curDay {
			if f != nil {
				_ = f.Close()
				f = nil
			}
			path := filepath.Join(t.dir, "ingest-"+day+".jsonl")
			nf, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640)
			if err != nil {
				t.metrics.ObserveTapDropped()
				return
			}
			f = nf
			curDay = day
		}
		n, err := f.Write(raw)
		if err != nil {
			t.metrics.ObserveTapDropped()
			return
		}
		bytesTotal += int64(n)
		t.metrics.ObserveTapWritten()
	}

	for {
		select {
		case rec := <-t.ch:
			writeRec(rec)
		case <-t.done:
			for {
				select {
				case rec := <-t.ch:
					writeRec(rec)
				default:
					return
				}
			}
		}
	}
}
