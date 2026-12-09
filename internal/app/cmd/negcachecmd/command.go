package negcachecmd

import (
	"fmt"
	"os"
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
					Usage: "Inspect geometry of an existing negative cache file",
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
						fmt.Printf("path=%s buckets=%d slots=%d size_bytes=%d\n", st.Path, st.Buckets, st.Slots, st.SizeBytes)
						return nil
					},
				},
			},
		},
	}
}
