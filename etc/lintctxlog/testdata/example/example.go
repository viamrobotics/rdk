// Package example holds the cases the ctxlog linter is tested against.
package example

import (
	"context"
	"time"

	"go.uber.org/zap"

	"go.viam.com/rdk/logging"
)

func hasContext(ctx context.Context, logger logging.Logger) {
	logger.Infof("a %d", 1)               // want CInfof(ctx
	logger.Errorw("b", "k", "v")          // want CErrorw(ctx
	logger.WithFields("k", "v").Warn("c") // want CWarn(ctx
	logger.CDebug(ctx, "d")
	logger.Info("e") //nolint:ctxlog
}

func noContext(logger logging.Logger) {
	logger.Info("a")
}

func derivedContext(ctx context.Context, logger logging.Logger) {
	timeoutCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	logger.Info("a") // want CInfo(timeoutCtx
	logger.CDebug(timeoutCtx, "b")
}

func closures(ctx context.Context, logger logging.Logger) (func(), func(context.Context)) {
	defer func() {
		logger.Info("deferred") // want CInfo(ctx
	}()
	go func() {
		logger.Info("spawned")
	}()
	later := func() {
		logger.Info("runs after the request")
	}
	ownContext := func(laterCtx context.Context) {
		logger.Info("has its own") // want CInfo(laterCtx
	}
	return later, ownContext
}

func otherLoggers(ctx context.Context, logger *zap.SugaredLogger) {
	logger.Info("no context-aware counterpart")
}

func backgroundOnly(logger logging.Logger) {
	ctx := context.Background()
	logger.Info("a")
	timeoutCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	logger.Info("b")
	logger.CDebug(timeoutCtx, "c")
}

func backgroundAfterParam(ctx context.Context, logger logging.Logger) {
	var workerCtx context.Context
	workerCtx, cancel := context.WithCancel(context.TODO())
	defer cancel()
	logger.Info("a") // want CInfo(ctx
	logger.CDebug(workerCtx, "b")
}

func localClosures(ctx context.Context, logger logging.Logger) func() {
	onlyCalled := func() {
		logger.Info("called below") // want CInfo(ctx
	}
	onlyCalled()
	defer onlyCalled()

	spawned := func() {
		logger.Info("started with go")
	}
	go spawned()

	calledFromGoroutine := func() {
		logger.Info("called inside a goroutine")
	}
	go func() {
		calledFromGoroutine()
	}()

	returned := func() {
		logger.Info("escapes")
	}
	returned()
	return returned
}
