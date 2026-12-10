package search

import (
	"fmt"
	"os"
	"strings"
	"github.com/spencernorton/DH-Waypoint/internal/database/dao"
	"github.com/spencernorton/DH-Waypoint/internal/lazy"
	"github.com/spencernorton/DH-Waypoint/internal/leanmode"
	"github.com/spencernorton/DH-Waypoint/internal/serving"
	"go.uber.org/fx"
	"time"
)

type Search interface {
	ContentSearch
	QueueJobSearch
	TorrentSearch
	TorrentContentSearch
	TorrentFilesSearch
}

// ServingSearch is the mandatory consumer view; internal processing retains Search.
type ServingSearch interface{ Search }

type search struct {
	q               *dao.Query
	adultPolicy     *serving.Policy
	leanStore       *leanmode.Store
	unlinkedTimeout time.Duration
	skipUnlinked    *bool
}

type Params struct {
	fx.In
	Query         lazy.Lazy[*dao.Query]
	ServingPolicy *serving.Policy
	LeanStore     *leanmode.Store `optional:"true"`
}

type Result struct {
	fx.Out
	Search        lazy.Lazy[Search]
	ServingSearch lazy.Lazy[ServingSearch]
}

func New(params Params) Result {
	return Result{
		ServingSearch: lazy.New(func() (ServingSearch, error) {
			if params.ServingPolicy == nil {
				return nil, fmt.Errorf("consumer serving policy is required")
			}
			q, err := params.Query.Get()
			if err != nil {
				return nil, err
			}
			return &search{q: q, adultPolicy: params.ServingPolicy, leanStore: params.LeanStore}, nil
		}),
		Search: lazy.New(func() (Search, error) {
			q, err := params.Query.Get()
			if err != nil {
				return nil, err
			}
			return &search{
				q: q,
			}, nil
		}),
	}
}

// ResolveSkipUnlinked reports whether ADMISSION_MODE=mapped_only is active so
// exact-identity searches skip the unlinked (content_id IS NULL) fallback scan
// after completing the bounded mapped-content lookup.
func ResolveSkipUnlinked() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("ADMISSION_MODE")), "mapped_only")
}

func (s search) shouldSkipUnlinked() bool {
	if s.skipUnlinked != nil {
		return *s.skipUnlinked
	}
	return ResolveSkipUnlinked()
}
