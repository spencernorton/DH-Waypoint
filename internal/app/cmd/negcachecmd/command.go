package negcachecmd

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/spencernorton/DH-Waypoint/internal/negcache"
	"github.com/urfave/cli/v2"
	"go.uber.org/fx"
)

type Params struct {
	fx.In
	Config negcache.Config
}

type Result struct {
	fx.Out
	Command *cli.Command `group:"commands"`
}

func New(p Params) Result {
	return Result{
		Command: &cli.Command{
			Name:  "negcache",
			Usage: "Manage and seed the compact negative infohash cache",
			Subcommands: []*cli.Command{
				{
					Name:  "seed",
					Usage: "Seed newline-delimited hex infohashes into a negative cache file",
					Flags: []cli.Flag{
						&cli.StringFlag{Name: "path", Value: p.Config.Path, Usage: "Target negative cache file path", Required: true},
						&cli.StringFlag{Name: "from-file", Usage: "Input file of newline-delimited hex infohashes ('-' for stdin)", Required: true},
						&cli.StringFlag{Name: "reason", Value: "rejected", Usage: "Rejection reason label (rejected, unmapped, adult, non_english, ...)"},
						&cli.DurationFlag{Name: "ttl", Value: 90 * 24 * time.Hour, Usage: "Expiry TTL for seeded entries"},
						&cli.Uint64Flag{Name: "max-entries", Value: p.Config.MaxEntries, Usage: "Fixed slot capacity of the negative cache file"},
					},
					Action: func(c *cli.Context) error {
						reason, err := negcache.ParseReason(c.String("reason"))
						if err != nil {
							return err
						}
						cfg := negcache.Config{
							Enabled:     true,
							Path:        c.String("path"),
							MaxEntries:  c.Uint64("max-entries"),
							RejectTTL:   c.Duration("ttl"),
							UnmappedTTL: c.Duration("ttl"),
						}
						store, err := negcache.Open(cfg, nil)
						if err != nil {
							return err
						}
						defer func() { _ = store.Close() }()

						srcPath := c.String("from-file")
						in := os.Stdin
						if srcPath != "-" {
							f, ferr := os.Open(srcPath)
							if ferr != nil {
								return ferr
							}
							defer func() { _ = f.Close() }()
							in = f
						}
						t0 := time.Now()
						n, err := store.SeedFromReader(in, reason, c.Duration("ttl"), t0)
						if err != nil {
							return err
						}
						st := store.Stats()
						fmt.Printf("seeded=%d reason=%s ttl=%s slots=%d size_bytes=%d evictions=%d elapsed=%s\n",
							n, reason.String(), c.Duration("ttl"), st.Slots, st.SizeBytes, st.Evictions, time.Since(t0).Round(time.Millisecond))
						return nil
					},
				},
				{
					Name:  "stats",
					Usage: "Inspect geometry and per-reason occupancy of an existing negative cache file",
					Flags: []cli.Flag{
						&cli.StringFlag{Name: "path", Value: p.Config.Path, Usage: "Negative cache file path", Required: true},
						&cli.Uint64Flag{Name: "max-entries", Value: p.Config.MaxEntries, Usage: "Slot capacity if creating/inspecting a custom-sized cache"},
					},
					Action: func(c *cli.Context) error {
						store, err := negcache.Open(negcache.Config{Enabled: true, Path: c.String("path"), MaxEntries: c.Uint64("max-entries")}, nil)
						if err != nil {
							return err
						}
						defer func() { _ = store.Close() }()
						st := store.Stats()
						counts, expired := store.ReasonCounts(time.Now())
						var totalActive int64
						reasons := make([]negcache.Reason, 0, len(counts))
						for r, n := range counts {
							totalActive += n
							reasons = append(reasons, r)
						}
						sort.Slice(reasons, func(i, j int) bool { return reasons[i] < reasons[j] })
						parts := make([]string, 0, len(reasons))
						for _, r := range reasons {
							parts = append(parts, fmt.Sprintf("%s=%d", r.String(), counts[r]))
						}
						fmt.Printf("path=%s buckets=%d slots=%d size_bytes=%d active=%d expired=%d reasons=[%s]\n",
							st.Path, st.Buckets, st.Slots, st.SizeBytes, totalActive, expired, strings.Join(parts, " "))
						return nil
					},
				},
				{
					Name:  "purge",
					Usage: "Purge negative cache entries matching a specific rejection reason while preserving all other entries",
					Flags: []cli.Flag{
						&cli.StringFlag{Name: "path", Value: p.Config.Path, Usage: "Negative cache file path", Required: true},
						&cli.StringFlag{Name: "reason", Usage: "Rejection reason label to purge (unsafe_payload, unmapped, ...)", Required: true},
						&cli.StringFlag{Name: "min-expiry", Usage: "Optional RFC3339 minimum expiry timestamp; entries expiring earlier are retained"},
						&cli.Uint64Flag{Name: "max-entries", Value: p.Config.MaxEntries, Usage: "Slot capacity if opening a custom-sized cache"},
					},
					Action: func(c *cli.Context) error {
						reason, err := negcache.ParseReason(c.String("reason"))
						if err != nil {
							return err
						}
						var minExp time.Time
						if raw := strings.TrimSpace(c.String("min-expiry")); raw != "" {
							parsed, perr := time.Parse(time.RFC3339, raw)
							if perr != nil {
								return fmt.Errorf("invalid --min-expiry (expected RFC3339): %w", perr)
							}
							minExp = parsed
						}
						store, err := negcache.Open(negcache.Config{Enabled: true, Path: c.String("path"), MaxEntries: c.Uint64("max-entries")}, nil)
						if err != nil {
							return err
						}
						defer func() { _ = store.Close() }()
						t0 := time.Now()
						purged, err := store.PurgeReason(reason, minExp)
						if err != nil {
							return err
						}
						fmt.Printf("purged=%d reason=%s min_expiry=%s elapsed=%s\n",
							purged, reason.String(), minExp.Format(time.RFC3339), time.Since(t0).Round(time.Millisecond))
						return nil
					},
				},
			},
		},
	}
}
