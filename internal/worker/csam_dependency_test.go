package worker

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
	"go.uber.org/zap"
)

func TestSelectiveEnableAutoEnablesCSAMBlocklistAndExplicitDisableFailsClosed(t *testing.T) {
	var started []string
	res, err := NewRegistry(RegistryParams{
		Workers: []Worker{
			NewWorker("dht_crawler", fx.Hook{
				OnStart: func(context.Context) error {
					started = append(started, "dht_crawler")
					return nil
				},
			}),
			NewWorker("csamblocklist", fx.Hook{
				OnStart: func(context.Context) error {
					started = append(started, "csamblocklist")
					return nil
				},
			}),
		},
		Logger: zap.NewNop().Sugar(),
	})
	require.NoError(t, err)

	// Selective --keys dht_crawler must auto-enable csamblocklist and start it first.
	require.NoError(t, res.Registry.Enable("dht_crawler"))
	require.NoError(t, res.Registry.Start(context.Background()))
	require.Equal(t, []string{"csamblocklist", "dht_crawler"}, started)
	require.NoError(t, res.Registry.Stop(context.Background()))

	// Explicitly disabling csamblocklist while dht_crawler is enabled must fail closed.
	res.Registry.EnableAll()
	require.NoError(t, res.Registry.Disable("csamblocklist"))
	err = res.Registry.Start(context.Background())
	require.ErrorIs(t, err, ErrCSAMBlocklistRequired)
}

func TestRegistryStopAggregatesErrors(t *testing.T) {
	stopErr := errors.New("crawler stop failed")
	res, err := NewRegistry(RegistryParams{
		Workers: []Worker{
			NewWorker("dht_crawler", fx.Hook{
				OnStop: func(context.Context) error { return stopErr },
			}),
			NewWorker("csamblocklist", fx.Hook{
				OnStop: func(context.Context) error { return nil },
			}),
		},
		Logger: zap.NewNop().Sugar(),
	})
	require.NoError(t, err)
	res.Registry.EnableAll()
	require.NoError(t, res.Registry.Start(context.Background()))
	err = res.Registry.Stop(context.Background())
	require.ErrorIs(t, err, stopErr)
}
