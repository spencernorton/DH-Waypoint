package blocking

import (
	"context"
	"encoding/binary"
	"errors"
	"testing"
	"time"

	"github.com/spencernorton/DH-Waypoint/internal/bloom"
	"github.com/spencernorton/DH-Waypoint/internal/cataloguerecovery"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
)

func TestRecoveryOffRejectsBlockBeforeBufferOrDatabaseAccess(t *testing.T) {
	hash := protocol.InfoHash{1}
	m := &manager{buffer: map[protocol.InfoHash]struct{}{}}
	for _, flush := range []bool{false, true} {
		if err := m.Block(context.Background(), []protocol.InfoHash{hash}, "blocking", "synthetic", flush); !errors.Is(err, cataloguerecovery.ErrDisabled) {
			t.Fatalf("Block error = %v, want recovery disabled", err)
		}
		if len(m.buffer) != 0 || m.filter != nil {
			t.Fatal("held removal changed buffer or bloom")
		}
	}
}

func TestRecoveryOffRejectsLegacyBufferedFlushBeforeDatabaseAccess(t *testing.T) {
	hash := protocol.InfoHash{1}
	m := &manager{buffer: map[protocol.InfoHash]struct{}{hash: {}}}
	if err := m.Flush(context.Background()); !errors.Is(err, cataloguerecovery.ErrDisabled) {
		t.Fatalf("Flush error = %v, want recovery disabled", err)
	}
	if len(m.buffer) != 1 || m.filter != nil {
		t.Fatal("held flush changed buffer or bloom")
	}
}

func TestIgnoreFiltersWithoutRecoveryWhileBlockStaysHeld(t *testing.T) {
	ignored, other := protocol.InfoHash{1}, protocol.InfoHash{2}
	m := &manager{
		buffer: map[protocol.InfoHash]struct{}{}, filter: bloom.NewDefaultStableBloomFilter(),
		maxBufferSize: 1000, maxFlushWait: time.Hour, lastFlushedAt: time.Now(),
	}
	m.Ignore([]protocol.InfoHash{ignored})
	kept, err := m.Filter(context.Background(), []protocol.InfoHash{ignored, other})
	if err != nil || len(kept) != 1 || kept[0] != other {
		t.Fatalf("Filter = %v, %v; want only the hash that was not ignored", kept, err)
	}
	if err := m.Block(context.Background(), []protocol.InfoHash{other}, "blocking", "synthetic", false); !errors.Is(err, cataloguerecovery.ErrDisabled) {
		t.Fatalf("Block error = %v, want recovery disabled", err)
	}
	if len(m.buffer) != 0 {
		t.Fatal("ignoring a hash let a held removal into the buffer")
	}
}

func TestFilterSkipsDatabaseFlushWhenBufferAndIgnoredAreEmpty(t *testing.T) {
	hash := protocol.InfoHash{9}
	stale := time.Now().Add(-2 * time.Hour)
	m := &manager{
		buffer:        map[protocol.InfoHash]struct{}{},
		filter:        bloom.NewDefaultStableBloomFilter(),
		maxBufferSize: 1000,
		maxFlushWait:  time.Minute,
		lastFlushedAt: stale,
	}
	// pool is nil: calling m.flush would panic, proving periodic empty Filter()
	// ticks advance lastFlushedAt in memory without rewriting pg_largeobject.
	kept, err := m.Filter(context.Background(), []protocol.InfoHash{hash})
	if err != nil || len(kept) != 1 || kept[0] != hash {
		t.Fatalf("Filter = %v, %v; want [%v], nil", kept, err, hash)
	}
	if !m.lastFlushedAt.After(stale) {
		t.Fatal("expected lastFlushedAt to advance on empty periodic tick")
	}
}

func TestShouldFlushThresholds(t *testing.T) {
	now := time.Now()
	m := &manager{
		buffer:        make(map[protocol.InfoHash]struct{}, 10000),
		ignored:       map[protocol.InfoHash]struct{}{{1}: {}},
		maxBufferSize: 10000,
		maxFlushWait:  time.Hour,
		lastFlushedAt: now.Add(-30 * time.Minute),
	}
	if m.shouldFlush() {
		t.Fatal("shouldFlush = true before maxBufferSize or maxFlushWait elapsed")
	}

	// Wait threshold (1h).
	m.lastFlushedAt = now.Add(-61 * time.Minute)
	if !m.shouldFlush() {
		t.Fatal("shouldFlush = false after maxFlushWait elapsed")
	}

	// Count threshold (10000 combined entries across buffer + ignored).
	m.lastFlushedAt = now
	for i := uint32(2); i < 10000; i++ {
		var raw [20]byte
		binary.BigEndian.PutUint32(raw[:4], i)
		m.buffer[protocol.InfoHashV1(raw)] = struct{}{}
	}
	// len(ignored)==1 + len(buffer)==9998 == 9999 < 10000.
	if m.shouldFlush() {
		t.Fatalf("shouldFlush = true at %d entries, want false below maxBufferSize", len(m.buffer)+len(m.ignored))
	}
	var last [20]byte
	binary.BigEndian.PutUint32(last[:4], 10000)
	m.buffer[protocol.InfoHashV1(last)] = struct{}{}
	if !m.shouldFlush() {
		t.Fatalf("shouldFlush = false at %d entries, want true at maxBufferSize", len(m.buffer)+len(m.ignored))
	}
}
