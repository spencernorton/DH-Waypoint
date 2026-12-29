package logging

import (
	"context"
	"os"

	"go.uber.org/fx"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

type Params struct {
	fx.In
	Config  Config
	CLIArgs []string `name:"cli_args" optional:"true"`
}

// stderrCommands lists CLI commands whose stdout carries machine-readable
// output so application logs must go to stderr.
var stderrCommands = map[string]struct{}{
	"rematch": {},
}

func logOutput(cliArgs []string) *os.File {
	if len(cliArgs) > 1 {
		if _, ok := stderrCommands[cliArgs[1]]; ok {
			return os.Stderr
		}
	}
	return os.Stdout
}

type Result struct {
	fx.Out
	Logger  *zap.Logger
	Sugar   *zap.SugaredLogger
	AppHook fx.Hook `group:"app_hooks"`
}

func New(params Params) Result {
	var appHook fx.Hook

	var encoder zapcore.Encoder
	if params.Config.JSON {
		encoder = zapcore.NewJSONEncoder(jsonEncoderConfig)
	} else {
		encoder = zapcore.NewConsoleEncoder(consoleEncoderConfig)
	}

	writeSyncer := zapcore.AddSync(logOutput(params.CLIArgs))

	opts := []zap.Option{
		zap.AddStacktrace(zapcore.ErrorLevel),
		zap.AddCaller(),
	}
	if params.Config.Development {
		opts = append(opts, zap.Development())
	}

	core := zapcore.NewCore(
		encoder,
		writeSyncer,
		levelToZapLevel(params.Config.Level),
	)

	if params.Config.FileRotator.Enabled {
		fWriteSyncer := newFileRotator(params.Config.FileRotator)
		core = zapcore.NewTee(
			core,
			zapcore.NewCore(
				zapcore.NewJSONEncoder(jsonEncoderConfig),
				fWriteSyncer,
				levelToZapLevel(params.Config.FileRotator.Level),
			),
		)
		appHook = fx.Hook{
			OnStop: func(context.Context) error {
				return fWriteSyncer.Close()
			},
		}
	}

	l := zap.New(core, opts...)

	return Result{
		Logger:  l,
		Sugar:   l.Sugar(),
		AppHook: appHook,
	}
}
