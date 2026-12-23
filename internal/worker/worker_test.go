package worker

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
	"go.uber.org/zap"
)

func TestRegistryStartRunsCsamBlocklistFirstAndStopsLast(t *testing.T) {
	// Repeat enough times to defeat Go map iteration randomization.
	for range 50 {
		var started, stopped []string
		mk := func(key string) Worker {
			return NewWorker(key, fx.Hook{
				OnStart: func(context.Context) error {
					started = append(started, key)
					return nil
				},
				OnStop: func(context.Context) error {
					stopped = append(stopped, key)
					return nil
				},
			})
		}

		res, err := NewRegistry(RegistryParams{
			Workers: []Worker{
				mk("dht_crawler"),
				mk("aaa_early"),
				mk("csamblocklist"),
				mk("zzz_late"),
			},
			Logger: zap.NewNop().Sugar(),
		})
		require.NoError(t, err)
		res.Registry.EnableAll()

		require.NoError(t, res.Registry.Start(context.Background()))
		require.Equal(t, []string{"csamblocklist", "aaa_early", "dht_crawler", "zzz_late"}, started)

		require.NoError(t, res.Registry.Stop(context.Background()))
		wantStop := slices.Clone(started)
		slices.Reverse(wantStop)
		require.Equal(t, wantStop, stopped)
	}
}

func TestRegistryStartFailsClosedBeforeCrawlerWhenCsamBlocklistFails(t *testing.T) {
	for range 25 {
		crawlerStarted := false
		csamErr := errors.New("csam local observations failed")
		res, err := NewRegistry(RegistryParams{
			Workers: []Worker{
				NewWorker("dht_crawler", fx.Hook{
					OnStart: func(context.Context) error {
						crawlerStarted = true
						return nil
					},
				}),
				NewWorker("csamblocklist", fx.Hook{
					OnStart: func(context.Context) error {
						return csamErr
					},
				}),
			},
			Logger: zap.NewNop().Sugar(),
		})
		require.NoError(t, err)
		res.Registry.EnableAll()

		err = res.Registry.Start(context.Background())
		require.ErrorIs(t, err, csamErr)
		require.False(t, crawlerStarted, "dht_crawler must never start when csamblocklist fails closed")
	}
}
