package admission

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/spencernorton/DH-Waypoint/internal/protocol/metainfo"
	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
	"go.uber.org/zap"
)

const (
	refusalSampleKind    = "refusal_sample_v1"
	refusalRetentionDays = 30  // UTC days kept, today included
	refusalReasonQuota   = 300 // distinct torrents per stage and reason
	refusalMaxGroups     = 1024
	refusalQueueRecords  = 4096
	refusalQueueBytes    = 64 << 20
	refusalFileOverhead  = 64 // memory for one queued file besides its path
	refusalRewriteName   = ".ingest-expiry.tmp"

	stratumBackground  = "background"
	stratumReasonQuota = "reason_quota"
)

// Every sample line starts with these bytes. They tell samples from ordinary
// tap records, which share the file names but are never expired.
var refusalSamplePrefix = []byte(`{"record":"` + refusalSampleKind + `",`)

var errUnsafeSink = errors.New("admission: refusal sample sink is not a plain directory or file")

// SampledFile is one entry of a torrent's original file list.
type SampledFile struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

// refusalSample is one JSONL line. Size and FilesCount describe Files, padding
// entries included, because an early refusal stops counting part-way.
// The order of the fields matters: Record comes first and Name follows the
// fields that a restart reads back.
type refusalSample struct {
	Record string `json:"record"`
	TelemetryRecord
	SamplingStratum string        `json:"sampling_stratum"`
	SamplingHash    string        `json:"sampling_hash"`
	SingleFile      bool          `json:"single_file"`
	FilesComplete   bool          `json:"files_complete"`
	Files           []SampledFile `json:"files"`
}

type queuedRefusal struct {
	sample refusalSample
	key    uint64
	cost   int64
}

// refusalSampler keeps a 30-day sample of final refusals. It records a fixed
// 2% of torrents, chosen by info hash, and tops each stage and reason up to
// 300 distinct torrents. Offer never blocks. One goroutine owns the files.
type refusalSampler struct {
	dir         string
	maxBytes    int64
	metrics     *Metrics
	logger      *zap.SugaredLogger
	ch          chan queuedRefusal
	queuedBytes atomic.Int64
	done        chan struct{}
	closed      atomic.Bool
	unusable    atomic.Bool // the sink could not be opened; retried hourly
	wg          sync.WaitGroup

	// groups holds the newest torrents written per stage and reason, at most
	// refusalReasonQuota each, with the UTC day of their file. A group below
	// the quota therefore lists every torrent it has in the window.
	mu     sync.Mutex
	loaded bool
	groups map[string]map[uint64]int64

	// Owned by the writer goroutine.
	root    *os.Root
	file    *os.File
	fileDay int64
	bytes   int64
	foreign map[string]int64 // expired files without samples, by size
}

func newRefusalSampler(dir string, maxBytes int64, metrics *Metrics, logger *zap.SugaredLogger) *refusalSampler {
	if dir == "" {
		return nil
	}
	if maxBytes <= 0 {
		maxBytes = 2 * 1024 * 1024 * 1024
	}
	if logger == nil {
		logger = zap.NewNop().Sugar()
	}
	s := &refusalSampler{
		dir:      filepath.Clean(dir),
		maxBytes: maxBytes,
		metrics:  metrics,
		logger:   logger,
		ch:       make(chan queuedRefusal, refusalQueueRecords),
		done:     make(chan struct{}),
		groups:   map[string]map[uint64]int64{},
		foreign:  map[string]int64{},
	}
	s.wg.Add(1)
	go s.run()
	return s
}

// refusalKey maps an info hash to its fixed place in the sample.
func refusalKey(infoHash string) uint64 {
	sum := sha256.Sum256([]byte(refusalSampleKind + "\x00" + infoHash))
	return binary.BigEndian.Uint64(sum[:8])
}

func inRefusalBackground(key uint64) bool { return key%100 < 2 }

func refusalGroup(rec TelemetryRecord) string { return rec.Stage + "\x00" + rec.Reason }

// Offer queues one final refusal if the sample needs it. mayRetain runs only
// for such refusals and has the last word on privacy.
func (s *refusalSampler) Offer(v metainfo.ValidatedInfo, rec TelemetryRecord, mayRetain func() bool) {
	if s == nil || s.closed.Load() {
		return
	}
	key := refusalKey(rec.InfoHash)
	background := inRefusalBackground(key)
	if !background && !s.wanted(refusalGroup(rec), key) {
		return
	}
	if s.unusable.Load() {
		s.metrics.ObserveTapDropped()
		return
	}
	if len(v.Files) == 0 { // as in stage 0
		v.Files = v.Info.Files
	}
	// Half of the queue is kept for the background sample, so a burst of one
	// new reason cannot crowd it out.
	maxRecords, maxCost := cap(s.ch), int64(refusalQueueBytes)
	stratum := stratumBackground
	if !background {
		maxRecords, maxCost = maxRecords/2, maxCost/2
		stratum = stratumReasonQuota
	}
	if len(s.ch) >= maxRecords || s.queuedBytes.Load() >= maxCost {
		s.metrics.ObserveTapDropped()
		return
	}
	cost := refusalCost(v, maxCost)
	if cost > maxCost {
		s.metrics.ObserveTapDropped()
		return
	}
	if s.queuedBytes.Add(cost) > maxCost {
		s.queuedBytes.Add(-cost)
		s.metrics.ObserveTapDropped()
		return
	}
	if !mayRetain() {
		s.queuedBytes.Add(-cost)
		return
	}
	if rec.ObservedAt == "" {
		rec.ObservedAt = time.Now().UTC().Format(time.RFC3339)
	}
	q := queuedRefusal{key: key, cost: cost, sample: refusalSample{
		Record:          refusalSampleKind,
		TelemetryRecord: rec,
		SamplingStratum: stratum,
		SamplingHash:    fmt.Sprintf("%016x", key),
	}}
	q.sample.setFiles(v)
	select {
	case s.ch <- q:
	default:
		s.queuedBytes.Add(-cost)
		s.metrics.ObserveTapDropped()
	}
}

func (s *refusalSampler) Close() {
	if s == nil || !s.closed.CompareAndSwap(false, true) {
		return
	}
	close(s.done)
	s.wg.Wait()
}

// isSingleFile mirrors stage 0: a v1 single-file torrent carries its name and
// length in the info dict, not in a file list.
func isSingleFile(v metainfo.ValidatedInfo) bool {
	return !v.Info.HasV2() && len(v.Info.Files) == 0
}

// refusalCost estimates the memory one queued refusal holds. It stops as soon
// as the total passes limit, so a huge file list is neither copied nor summed.
func refusalCost(v metainfo.ValidatedInfo, limit int64) int64 {
	cost := int64(1024 + len(v.Info.BestName()))
	if isSingleFile(v) {
		return cost
	}
	for i := range v.Files {
		cost += refusalFileOverhead
		for _, part := range v.Files[i].BestPath() {
			cost += int64(len(part)) + 1
		}
		if cost > limit {
			break
		}
	}
	return cost
}

// setFiles copies the original file list in its original order.
func (r *refusalSample) setFiles(v metainfo.ValidatedInfo) {
	r.SingleFile = isSingleFile(v)
	if r.SingleFile {
		r.Files = []SampledFile{{Path: v.Info.BestName(), Size: v.Info.Length}}
	} else {
		r.Files = make([]SampledFile, len(v.Files))
		for i := range v.Files {
			r.Files[i] = SampledFile{Path: strings.Join(v.Files[i].BestPath(), "/"), Size: v.Files[i].Length}
		}
	}
	r.FilesComplete = len(r.Files) > 0
	r.FilesCount = len(r.Files)
	r.Size = 0
	for _, f := range r.Files {
		r.FilesComplete = r.FilesComplete && f.Path != ""
		if f.Size > 0 {
			r.Size += min(f.Size, math.MaxInt64-r.Size)
		}
	}
}

// wanted reports whether a group still needs this torrent for its quota.
// Until the earlier samples are counted, everything is a candidate and the
// writer decides.
func (s *refusalSampler) wanted(group string, key uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.loaded {
		return true
	}
	keys, ok := s.groups[group]
	if !ok {
		return len(s.groups) < refusalMaxGroups
	}
	_, seen := keys[key]
	return !seen && len(keys) < refusalReasonQuota
}

func (s *refusalSampler) remember(group string, key uint64, day int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys, ok := s.groups[group]
	if !ok {
		if len(s.groups) >= refusalMaxGroups {
			return
		}
		keys = map[uint64]int64{}
		s.groups[group] = keys
	}
	keys[key] = max(keys[key], day)
	if len(keys) <= refusalReasonQuota {
		return
	}
	oldest, oldestDay := key, day
	for k, d := range keys {
		if d < oldestDay {
			oldest, oldestDay = k, d
		}
	}
	delete(keys, oldest)
}

func utcDay(t time.Time) int64 { return t.Unix() / 86400 }

func refusalFileName(day int64) string {
	return "ingest-" + time.Unix(day*86400, 0).UTC().Format(time.DateOnly) + ".jsonl"
}

// refusalFileDay accepts exactly the names the tap writes.
func refusalFileDay(name string) (int64, bool) {
	date, ok := strings.CutPrefix(name, "ingest-")
	if !ok {
		return 0, false
	}
	date, ok = strings.CutSuffix(date, ".jsonl")
	if !ok {
		return 0, false
	}
	t, err := time.Parse(time.DateOnly, date)
	if err != nil {
		return 0, false
	}
	return utcDay(t), true
}

// nextRefusalMaintenance is one hour away, or the next UTC midnight if that
// comes first, so a day's file goes as soon as its first sample is 30 days old.
func nextRefusalMaintenance(now time.Time) time.Duration {
	midnight := time.Unix((utcDay(now)+1)*86400, 0)
	return max(time.Second, min(time.Hour, midnight.Sub(now)))
}

func (s *refusalSampler) run() {
	defer s.wg.Done()
	defer func() {
		s.closeFile()
		if s.root != nil {
			_ = s.root.Close()
		}
	}()
	s.maintain()
	timer := time.NewTimer(nextRefusalMaintenance(time.Now()))
	defer timer.Stop()
	for {
		select {
		case q := <-s.ch:
			s.handle(q)
		case <-timer.C:
			s.maintain()
			timer.Reset(nextRefusalMaintenance(time.Now()))
		case <-s.done:
			for {
				select {
				case q := <-s.ch:
					s.handle(q)
				default:
					return
				}
			}
		}
	}
}

// handle makes the final quota decision and writes the sample. Only written
// samples count towards a quota, so a dropped one can be replaced.
func (s *refusalSampler) handle(q queuedRefusal) {
	defer s.queuedBytes.Add(-q.cost)
	group := refusalGroup(q.sample.TelemetryRecord)
	if q.sample.SamplingStratum == stratumReasonQuota {
		if !s.wanted(group, q.key) {
			return // enough arrived while this one was queued
		}
		if !s.loaded { // the sink is unusable, or it closed while loading
			s.metrics.ObserveTapDropped()
			return
		}
	}
	day := utcDay(time.Now())
	if err := s.write(q.sample, day); err != nil {
		s.metrics.ObserveTapDropped()
		s.logger.Debugw("refusal sample dropped", "err", err)
		return
	}
	s.remember(group, q.key, day)
	s.metrics.ObserveTapWritten()
}

var errSinkFull = errors.New("admission: refusal sample sink is at its byte limit")

func (s *refusalSampler) write(sample refusalSample, day int64) error {
	if s.root == nil {
		return errUnsafeSink
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(sample); err != nil {
		return err
	}
	// The last eighth of the byte limit is for the reason quotas, so the
	// background sample cannot starve a rare reason.
	limit := s.maxBytes
	if sample.SamplingStratum == stratumBackground {
		limit -= limit / 8
	}
	if int64(buf.Len()) > limit-s.bytes {
		return errSinkFull
	}
	if s.file == nil || s.fileDay != day {
		s.closeFile()
		if err := s.openDay(day); err != nil {
			return err
		}
	}
	// Reopening may have added one byte to finish a torn record.
	if int64(buf.Len()) > limit-s.bytes {
		return errSinkFull
	}
	n, err := s.file.Write(buf.Bytes())
	s.bytes += int64(n)
	if err != nil {
		s.closeFile() // reopening ends the torn line
	}
	return err
}

func (s *refusalSampler) closeFile() {
	if s.file != nil {
		_ = s.file.Close()
		s.file = nil
	}
}

func (s *refusalSampler) openDay(day int64) error {
	f, info, err := s.openPlain(refusalFileName(day), os.O_CREATE|os.O_APPEND|os.O_RDWR)
	if err != nil {
		return err
	}
	if info.Size() > 0 {
		var last [1]byte
		if _, err = f.ReadAt(last[:], info.Size()-1); err == nil && last[0] != '\n' {
			var n int
			n, err = f.Write([]byte{'\n'})
			s.bytes += int64(n)
		}
		if err != nil {
			_ = f.Close()
			return err
		}
	}
	s.file, s.fileDay = f, day
	return nil
}

// openPlain opens a regular file of the sink directory. It refuses symbolic
// links, hard links and devices, which could send samples elsewhere.
func (s *refusalSampler) openPlain(name string, flag int) (*os.File, fs.FileInfo, error) {
	if info, err := s.root.Lstat(name); err == nil && !info.Mode().IsRegular() {
		return nil, nil, errUnsafeSink
	}
	f, err := s.root.OpenFile(name, flag|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err == nil {
		var named fs.FileInfo
		named, err = s.root.Lstat(name)
		if err == nil {
			stat, ok := info.Sys().(*syscall.Stat_t)
			if !info.Mode().IsRegular() || !ok || stat.Nlink != 1 || !os.SameFile(info, named) ||
				(flag&os.O_APPEND != 0 && (info.Mode().Perm()&0o077 != 0 || int(stat.Uid) != os.Geteuid())) {
				err = errUnsafeSink
			}
		}
	}
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

func (s *refusalSampler) openRoot() error {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	named, err := os.Lstat(s.dir)
	if err != nil {
		return err
	}
	// Do not write samples where another user can replace the sink.
	if !named.IsDir() || named.Mode().Perm()&0o022 != 0 {
		return errUnsafeSink
	}
	root, err := os.OpenRoot(s.dir)
	if err != nil {
		return err
	}
	if opened, err := root.Stat("."); err != nil || !os.SameFile(named, opened) {
		_ = root.Close()
		return errUnsafeSink
	}
	s.root = root
	return nil
}

// maintain opens the sink, removes samples past their retention, counts the
// bytes in use and, the first time, the samples of earlier runs. It retries
// whatever failed at the next call.
func (s *refusalSampler) maintain() {
	if s.root == nil {
		err := s.openRoot()
		s.unusable.Store(err != nil)
		if err != nil {
			s.logger.Warnw("refusal sampling cannot use its sink; samples are dropped", "err", err)
			return
		}
	}
	today := utcDay(time.Now())
	cutoff := today - refusalRetentionDays // the last expired day
	if s.fileDay != today {
		s.closeFile()
	}
	dir, err := s.root.Open(".")
	if err != nil {
		s.logger.Warnw("refusal sampling cannot list its sink", "err", err)
		return
	}
	names, err := dir.Readdirnames(-1)
	_ = dir.Close()
	if err != nil {
		s.logger.Warnw("refusal sampling cannot list its sink", "err", err)
		return
	}
	s.mu.Lock()
	for group, keys := range s.groups {
		for key, day := range keys {
			if day <= cutoff {
				delete(keys, key)
			}
		}
		if len(keys) == 0 {
			delete(s.groups, group)
		}
	}
	s.mu.Unlock()

	var used int64
	var current []int64
	for _, name := range names {
		info, err := s.root.Lstat(name)
		if err != nil || info.IsDir() {
			continue
		}
		size := info.Size()
		if day, ok := refusalFileDay(name); ok {
			if day <= cutoff {
				if size, err = s.expire(name, size); err != nil {
					s.logger.Warnw("refusal samples past their retention could not be removed", "file", name, "err", err)
				}
			} else if day <= today {
				current = append(current, day)
			}
		}
		used += size
	}
	s.bytes = used

	if s.loaded {
		return
	}
	for _, day := range current {
		if s.closed.Load() {
			return
		}
		if err := s.load(day); err != nil {
			s.logger.Warnw("earlier refusal samples could not be counted", "file", refusalFileName(day), "err", err)
		}
	}
	s.mu.Lock()
	s.loaded = true
	s.mu.Unlock()
}

// load counts the samples an earlier run wrote on one day.
func (s *refusalSampler) load(day int64) error {
	f, _, err := s.openPlain(refusalFileName(day), os.O_RDONLY)
	if err != nil {
		return err
	}
	defer f.Close()
	_, _, err = scanRefusalFile(f, io.Discard, func(head []byte) {
		// Everything needed comes before the name and the file list.
		end := bytes.Index(head, []byte(`,"name":`))
		if end < 0 {
			return
		}
		var rec TelemetryRecord
		if json.Unmarshal(append(head[:end:end], '}'), &rec) == nil {
			s.remember(refusalGroup(rec), refusalKey(rec.InfoHash), day)
		}
	})
	return err
}

// expire removes the samples of one expired day and returns the bytes left.
// Ordinary tap records from before the mode was switched on stay in place.
func (s *refusalSampler) expire(name string, size int64) (int64, error) {
	if kept, ok := s.foreign[name]; ok && kept == size {
		return size, nil
	}
	f, info, err := s.openPlain(name, os.O_RDONLY)
	if err != nil {
		return size, err
	}
	defer f.Close()
	samples, others, err := scanRefusalFile(f, io.Discard, nil)
	if err != nil {
		return size, err
	}
	if samples == 0 {
		s.foreign[name] = size
		return size, nil
	}
	if others == 0 {
		if err := s.root.Remove(name); err != nil {
			return size, err
		}
		return 0, nil
	}

	// A day with both kinds: keep the other lines.
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return size, err
	}
	if err := s.root.Remove(refusalRewriteName); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return size, err
	}
	tmp, err := s.root.OpenFile(refusalRewriteName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm())
	if err != nil {
		return size, err
	}
	_, _, err = scanRefusalFile(f, tmp, nil)
	if err == nil {
		err = tmp.Sync()
	}
	left, serr := tmp.Stat()
	err = errors.Join(err, serr, tmp.Close())
	if err == nil {
		err = s.root.Rename(refusalRewriteName, name)
	}
	if err != nil {
		_ = s.root.Remove(refusalRewriteName)
		return size, err
	}
	s.foreign[name] = left.Size()
	return left.Size(), nil
}

// scanRefusalFile reads a sink file line by line in bounded memory. It calls
// sample with the first bytes of every whole sample line and copies the lines
// that are not samples to keep. A torn sample line still counts as a sample.
func scanRefusalFile(r io.Reader, keep io.Writer, sample func(head []byte)) (samples, others int, err error) {
	br := bufio.NewReaderSize(r, 64<<10)
	var (
		head          []byte
		inLine, owned bool
		last          byte // last byte of the line so far
	)
	for {
		chunk, rerr := br.ReadSlice('\n')
		if len(chunk) > 0 {
			body := bytes.TrimSuffix(chunk, []byte{'\n'})
			if !inLine {
				owned = bytes.HasPrefix(body, refusalSamplePrefix) ||
					len(body) > len(`{"r`) && bytes.HasPrefix(refusalSamplePrefix, body)
				switch {
				case owned:
					samples++
					head = append(head[:0], body[:min(len(body), 4096)]...)
				case len(body) > 0:
					others++
				}
				last = 0
			}
			if len(body) > 0 {
				last = body[len(body)-1]
			}
			inLine = len(body) == len(chunk)
			if !owned {
				if _, err := keep.Write(chunk); err != nil {
					return samples, others, err
				}
			} else if !inLine && last == '}' && sample != nil {
				sample(head)
			}
		}
		switch {
		case rerr == nil, errors.Is(rerr, bufio.ErrBufferFull):
		case errors.Is(rerr, io.EOF):
			return samples, others, nil
		default:
			return samples, others, rerr
		}
	}
}

// A general refusal reason can cover multiple findings. Never treat the
// reason or the lack of a specific finding as proof of eligibility. Older
// processors can establish a complete inspection through their admission
// trace. A refusal with an opaque exclusion requires explicit permission.
func refusalInspectionComplete(result *v1.Result) bool {
	if result == nil || len(result.Trace) == 0 {
		return false
	}
	switch result.Outcome {
	case v1.Completed, v1.Abstained, v1.Excluded:
	default:
		return false
	}
	if result.Proposal != nil && result.Proposal.Exclusion != nil {
		if result.Outcome != v1.Excluded || isCSAMTelemetrySensitive(result.Proposal.Exclusion.Reason) {
			return false
		}
	}
	var trace struct {
		Plugins struct {
			Incomplete *bool           `json:"incomplete_input"`
			Hold       *bool           `json:"policy2_hold"`
			Eligible   json.RawMessage `json:"refusal_sample_allowed"`
			Admission  struct {
				Admitted *bool  `json:"admitted"`
				Outcome  string `json:"outcome"`
			} `json:"admission"`
		} `json:"plugins"`
	}
	if json.Unmarshal(result.Trace, &trace) != nil {
		return false
	}
	p := trace.Plugins
	if p.Incomplete == nil || *p.Incomplete || p.Hold == nil || *p.Hold || p.Admission.Admitted == nil {
		return false
	}
	if len(p.Eligible) != 0 {
		// Reject nulls and strings as well as an explicit denial.
		if !bytes.Equal(p.Eligible, []byte("true")) {
			return false
		}
		if result.Outcome == v1.Excluded {
			return result.Proposal != nil && result.Proposal.Exclusion != nil && result.Proposal.Exclusion.Reason != "" && p.Admission.Outcome == "excluded" && !*p.Admission.Admitted
		}
	}
	switch result.Outcome {
	case v1.Completed:
		return *p.Admission.Admitted && p.Admission.Outcome == "admitted"
	case v1.Abstained:
		return !*p.Admission.Admitted && p.Admission.Outcome == "abstained"
	}
	return false
}
