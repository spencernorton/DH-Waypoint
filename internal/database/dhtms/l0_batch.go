package dhtms

import (
	"context"
	"fmt"
	"time"
	"unicode/utf8"
)

const (
	// l0BatchBytes bounds one /v1/l0/upsert body. dh-tmsd refuses bodies over
	// 16 MiB; half of that also keeps each synced write well inside the timeout.
	l0BatchBytes = 8 * 1024 * 1024
	// Matches MAX_FILE_TOKENS_PER_DOC, including tokens beyond the 256
	// files that the daemon can return in a hydrated search result.
	l0MaxFileTokens = 2048

	l0RequestOverhead = 64  // the request object around docs
	l0ItemOverhead    = 640 // an item's keys, punctuation and widest numbers
	l0FileOverhead    = 64  // the same for one of its files
)

// markRebuildLocked schedules a debounced rebuild. The checkpoint stores it
// before any outbox row that depends on it is deleted.
func (s *Syncer) markRebuildLocked() {
	if !s.pendingRebuild {
		s.pendingRebuild = true
		s.firstNewHashAt = time.Now()
	}
}

// upsertL0Locked sends items in order, in as many requests as their size needs,
// and stops at the first failure. assigned, if set, receives the doc id of every
// item the daemon confirmed, including those confirmed before a failure.
//
// An item too large for any request is left to a rebuild, whose stream has no
// such limit. Its policy does not depend on it and still applies now.
func (s *Syncer) upsertL0Locked(ctx context.Context, items []L0UpsertItem, assigned func(i int, docID uint32)) error {
	send := func(start, end int) error {
		if start == end {
			return nil
		}
		resp, err := s.client.L0Upsert(ctx, L0UpsertRequest{Docs: items[start:end], Sync: true})
		if err != nil {
			return fmt.Errorf("docs %d-%d of %d: %w", start+1, end, len(items), err)
		}
		if (s.cfg.CompactDocs > 0 && resp.L0Count >= s.cfg.CompactDocs) ||
			(s.cfg.CompactWALBytes > 0 && resp.L0WALBytes >= uint64(s.cfg.CompactWALBytes)) {
			s.markRebuildLocked()
		}
		if assigned != nil {
			if len(resp.DocIDs) != end-start {
				s.markRebuildLocked()
				return fmt.Errorf("expected %d assigned document IDs, got %d", end-start, len(resp.DocIDs))
			}
			for i, docID := range resp.DocIDs {
				assigned(start+i, docID)
			}
		}
		return nil
	}

	start, size := 0, l0RequestOverhead
	for i := range items {
		n := fitL0Item(&items[i])
		tooLarge := l0RequestOverhead+n > l0BatchBytes
		if tooLarge || size+n > l0BatchBytes {
			if err := send(start, i); err != nil {
				return err
			}
			start, size = i, l0RequestOverhead
		}
		if tooLarge {
			s.logger.Warnw("document too large for a live update; it waits for the next rebuild",
				"bytes", n, "files", items[i].FilesCount)
			s.markRebuildLocked()
			start = i + 1
			continue
		}
		size += n
	}
	return send(start, len(items))
}

// fitL0Item omits a suffix only once we know the daemon has enough
// file tokens. Each path containing an ASCII letter or digit contributes
// at least one token. Counting this lower bound avoids duplicating the
// tokenizer or losing deep-file search terms. FilesCount keeps the total.
func fitL0Item(item *L0UpsertItem) int {
	if len(item.Files) > l0MaxFileTokens {
		paths := 0
		for i, f := range item.Files {
			for j := 0; j < len(f.Path); j++ {
				c := f.Path[j]
				if ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z') || ('0' <= c && c <= '9') {
					paths++
					break
				}
			}
			if paths == l0MaxFileTokens {
				item.Files = item.Files[:i+1]
				break
			}
		}
	}
	return l0ItemSize(item)
}

// l0ItemSize is a close upper bound on item's JSON size, found without encoding it.
func l0ItemSize(item *L0UpsertItem) int {
	n := l0ItemOverhead + jsonStringSize(item.InfoHashV1) + jsonStringSize(item.InfoHashV2) +
		jsonStringSize(item.Name) + jsonStringSize(item.EpisodesJson) + jsonStringSize(item.ReleaseGroup)
	for _, p := range item.FilePaths {
		n += jsonStringSize(p) + len(`"",`)
	}
	for i := range item.Files {
		f := &item.Files[i]
		n += l0FileOverhead + jsonStringSize(f.Path) + jsonStringSize(f.Extension)
	}
	return n
}

// jsonStringSize bounds the bytes encoding/json writes for s, without quotes.
func jsonStringSize(s string) int {
	n := len(s)
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			switch {
			case c == '"' || c == '\\':
				n++
			case c < ' ' || c == '<' || c == '>' || c == '&':
				n += 5 // \u00XX
			}
			i++
			continue
		}
		r, width := utf8.DecodeRuneInString(s[i:])
		if (r == utf8.RuneError && width == 1) || r == '\u2028' || r == '\u2029' {
			n += 6 - width // \uXXXX
		}
		i += width
	}
	return n
}
