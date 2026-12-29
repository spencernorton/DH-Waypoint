package logging

import (
	"bytes"
	"io"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
	"go.uber.org/zap"
)

func TestLoggerOutputRouteByCommand(t *testing.T) {
	require.Equal(t, os.Stderr, logOutput([]string{"dh-waypoint", "rematch"}))
	require.Equal(t, os.Stderr, logOutput([]string{"dh-waypoint", "rematch", "--apply"}))
	require.Equal(t, os.Stdout, logOutput([]string{"dh-waypoint", "worker", "run"}))
	require.Equal(t, os.Stdout, logOutput([]string{"dh-waypoint"}))
	require.Equal(t, os.Stdout, logOutput(nil))
}

func TestNewWritesRematchLogsToStderrAndOtherCommandsToStdout(t *testing.T) {
	capture := func(args []string) (stdout, stderr string) {
		origOut, origErr := os.Stdout, os.Stderr
		outR, outW, err := os.Pipe()
		require.NoError(t, err)
		errR, errW, err := os.Pipe()
		require.NoError(t, err)
		os.Stdout, os.Stderr = outW, errW
		t.Cleanup(func() {
			os.Stdout, os.Stderr = origOut, origErr
		})

		res := New(Params{
			Config:  Config{Level: "info"},
			CLIArgs: args,
		})
		res.Logger.Info("route-check-message")
		_ = res.Logger.Sync()

		os.Stdout, os.Stderr = origOut, origErr
		require.NoError(t, outW.Close())
		require.NoError(t, errW.Close())

		var outBuf, errBuf bytes.Buffer
		_, err = io.Copy(&outBuf, outR)
		require.NoError(t, err)
		_, err = io.Copy(&errBuf, errR)
		require.NoError(t, err)
		require.NoError(t, outR.Close())
		require.NoError(t, errR.Close())
		return outBuf.String(), errBuf.String()
	}

	out, errOut := capture([]string{"dh-waypoint", "rematch", "--file", "-"})
	require.Empty(t, out, "rematch must keep stdout clean for result lines")
	require.Contains(t, errOut, "route-check-message")

	out, errOut = capture([]string{"dh-waypoint", "worker", "run"})
	require.Contains(t, out, "route-check-message")
	require.Empty(t, errOut)

	// Verify fx optional cli_args injection wires cleanly.
	var injected *zap.Logger
	app := fx.New(
		fx.NopLogger,
		fx.Provide(
			func() Config { return Config{Level: "info"} },
			fx.Annotated{
				Name:   "cli_args",
				Target: func() []string { return []string{"dh-waypoint", "rematch"} },
			},
			New,
		),
		fx.Populate(&injected),
	)
	require.NoError(t, app.Err())
	require.NotNil(t, injected)
}
