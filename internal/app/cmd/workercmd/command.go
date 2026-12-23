package workercmd

import (
	"context"
	"fmt"
	"time"

	"github.com/spencernorton/DH-Waypoint/internal/lazy"
	"github.com/spencernorton/DH-Waypoint/internal/worker"
	"github.com/urfave/cli/v2"
	"go.uber.org/fx"
	"gorm.io/gorm"
)

type Params struct {
	fx.In
	Workers worker.Registry
	DB      lazy.Lazy[*gorm.DB]
}

type Result struct {
	fx.Out
	Command *cli.Command `group:"commands"`
}

// stopTimeout bounds the worker stop hooks. It matches the default grace
// period Docker allows between SIGTERM and SIGKILL.
const stopTimeout = 10 * time.Second

func New(p Params) (Result, error) {
	cmd := &cli.Command{
		Name: "worker",
		Subcommands: []*cli.Command{
			{
				Name: "run",
				Flags: []cli.Flag{
					&cli.BoolFlag{
						Name:  "all",
						Value: false,
					},
					&cli.StringSliceFlag{
						Name: "keys",
					},
				},
				Action: func(ctx *cli.Context) error {
					if ctx.Bool("all") {
						p.Workers.EnableAll()
					} else {
						if err := p.Workers.Enable(ctx.StringSlice("keys")...); err != nil {
							return err
						}
					}
					// Opening the database applies pending migrations. Workers
					// with their own pool would otherwise run on the old schema.
					if _, err := p.DB.Get(); err != nil {
						return err
					}
					if err := p.Workers.Start(ctx.Context); err != nil {
						return err
					}
					<-ctx.Done()
					return nil
				},
				After: func(ctx *cli.Context) error {
					// The command context is already cancelled when a stop signal
					// ended the run; stop hooks need a live one to finish their work.
					stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx.Context), stopTimeout)
					defer cancel()
					return p.Workers.Stop(stopCtx)
				},
			},
			{
				Name: "list",
				Action: func(ctx *cli.Context) error {
					for _, w := range p.Workers.Workers() {
						_, _ = fmt.Fprintln(ctx.App.Writer, w.Key())
					}
					return nil
				},
			},
		},
	}

	return Result{Command: cmd}, nil
}
