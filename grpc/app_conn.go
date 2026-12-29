package grpc

import (
	"context"
	"encoding/base64"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.viam.com/utils"
	"go.viam.com/utils/grpchelpers"
	"go.viam.com/utils/rpc"
	"google.golang.org/grpc/connectivity"

	"go.viam.com/rdk/logging"
	rutils "go.viam.com/rdk/utils"
	"go.viam.com/rdk/utils/contextutils"
	"go.viam.com/rdk/web/networkcheck"
)

// AppConn maintains an underlying client connection meant to be used globally to connect to App. The `AppConn` constructor repeatedly
// attempts to dial App until a connection is successfully established.
type AppConn struct {
	*ReconfigurableClientConn

	activeBackgroundWorkers *utils.StoppableWorkers
}

// NewAppConn creates an `AppConn` instance with a gRPC client connection to App. An initial dial attempt blocks. If it errors, the error
// is returned. If it times out, an `AppConn` object with a nil underlying client connection will return. Serialized attempts at
// establishing a connection to App will continue to occur, however, in a background Goroutine. These attempts will continue until a
// connection is made. If `cloud` is nil, an `AppConn` with a nil underlying connection will return, and the background dialer will not
// start.
func NewAppConn(ctx context.Context, appAddress, partID string, cloudCreds rpc.DialOption, logger logging.Logger) (rpc.ClientConn, error) {
	appConn := &AppConn{
		ReconfigurableClientConn: &ReconfigurableClientConn{Logger: logger.Sublogger("app_conn")},
		activeBackgroundWorkers:  utils.NewStoppableWorkers(ctx),
	}

	grpcURL, err := url.Parse(appAddress)
	if err != nil {
		return nil, err
	}

	dialOpts := make([]rpc.DialOption, 0, 2)

	if cloudCreds != nil {
		dialOpts = append(dialOpts, cloudCreds)
	}

	if grpcURL.Scheme == "http" {
		dialOpts = append(dialOpts, rpc.WithInsecure())
	}

	ctxWithTimeout, ctxWithTimeoutCancel := contextutils.GetTimeoutCtx(ctx, true, partID, logger)
	defer ctxWithTimeoutCancel()
	// there will always be a deadline
	if deadline, ok := ctxWithTimeout.Deadline(); ok {
		logger.CInfow(
			ctx,
			"attempting to establish initial global connection to app",
			"url",
			grpcURL.Host,
			"start_time",
			time.Now().String(),
			"deadline",
			deadline.String(),
		)
	}

	// lock not necessary here because call is blocking
	appConn.conn, err = createConnection(ctxWithTimeout, partID, grpcURL.Host, logger, dialOpts...)
	if err == nil {
		appConn.watchState(grpcURL.Host, logger)
		return appConn, nil
	}
	logger.CInfow(
		ctx,
		"failed to establish initial global connection to app, starting background worker to establish connection...",
		"url",
		grpcURL.Host,
		"error",
		err,
	)

	appConn.activeBackgroundWorkers.Add(func(ctx context.Context) {
		// Upon failing to dial app.viam.com, run DNS and packet loss checks asynchronously
		// to reveal more network information.
		networkcheck.TestDNS(ctx, logger, false /* non-verbose to only log failures */)
		networkcheck.TestPacketLoss(ctx, logger, false /* non-verbose to only log failures */)
	})
	appConn.activeBackgroundWorkers.Add(func(ctx context.Context) {
		for {
			if ctx.Err() != nil {
				return
			}

			ctxWithTimeout, ctxWithTimeoutCancel := contextutils.GetTimeoutCtx(ctx, false, partID, logger)
			conn, err := createConnection(ctxWithTimeout, partID, grpcURL.Host, logger, dialOpts...)
			ctxWithTimeoutCancel()
			if err != nil {
				logger.CDebugw(ctxWithTimeout, "error while dialing app. Could not establish global, unified connection", "error", err)

				continue
			}
			logger.CInfow(ctx, "successfully established global connection to app", "url", grpcURL.Host)
			appConn.connMu.Lock()
			appConn.conn = conn
			appConn.connMu.Unlock()
			appConn.watchState(grpcURL.Host, logger)

			return
		}
	})

	return appConn, nil
}

func jwtInfo(partID, host string) (string, string) {
	cacheDir := filepath.Join(rutils.ViamDotDir, "grpc")
	jwtFilename := base64.RawURLEncoding.EncodeToString([]byte(partID + "_" + host))
	jwtPath := filepath.Join(cacheDir, jwtFilename+".jwt")

	return cacheDir, jwtPath
}

func jwtCacheWrite(partID, host, jwt string) error {
	cacheDir, jwtPath := jwtInfo(partID, host)

	err := os.MkdirAll(cacheDir, 0o700)
	if err != nil {
		return err
	}

	// NOTE(benjirewis): This AtomicStore can fail on Windows if someone already has the
	// file open (this viam-server process will not have the cache file open for reading at
	// this point in the code). If that failure happens, the JWT token will not be cached
	// until the next lifetime of viam-server. This could leave us without a JWT token if
	// app's authentication system is down at the same time. This is an edge we are willing
	// to accept.
	return rutils.AtomicStoreCleanup(jwtPath, strings.NewReader(jwt), "*.jwt.tmp")
}

func jwtCacheRead(partID, host string) (string, error) {
	_, jwtPath := jwtInfo(partID, host)

	//nolint:gosec
	jwtData, err := os.ReadFile(jwtPath)
	if err != nil {
		return "", err
	}
	return string(jwtData), nil
}

// Creates a connection to app that will use the cached JWT for gRPC requests sent on the
// connection. This path does _not_ call Authenticate to get a new JWT, and there's no
// guarantee that the cached JWT will still be valid (although app-issued JWTs do not
// currently expire). This method is our only fallback when Authenticate has failed.
// Authenticate may be failing because app's authentication system is down.
func createConnectionWithCachedJWT(ctx context.Context, partID, host string,
	logger utils.ZapCompatibleLogger, dialOpts ...rpc.DialOption,
) (rpc.ClientConn, error) {
	cachedJwt, cacheErr := jwtCacheRead(partID, host)
	if cacheErr != nil {
		// Failure to read the JWT from the cache means we cannot continue.
		return nil, cacheErr
	}
	// Create a connection that will use the cached JWT for authentication
	newConn, newErr := rpc.DialDirectGRPC(ctx, host, logger, append(dialOpts, rpc.WithInitialAccessToken(cachedJwt))...)
	if newErr != nil {
		return nil, newErr
	}
	return newConn, nil
}

// createConnection creates a connection to app.
//
// Connection creation can cache a new JWT upon success, and can fallback to a cached JWT
// in the event that authentication fails (app's authentication system may be down).
func createConnection(ctx context.Context,
	partID, host string,
	logger utils.ZapCompatibleLogger,
	dialOpts ...rpc.DialOption,
) (rpc.ClientConn, error) {
	// If Authenticate succeeds, cache the JWT to disk.
	dialOpts = append(dialOpts, rpc.WithAccessTokenHandler(func(freshJwt string) {
		if cacheErr := jwtCacheWrite(partID, host, freshJwt); cacheErr != nil {
			logger.Warnw("could not write to JWT cache", "error", cacheErr)
		}
	}))

	// Create a connection to app.
	conn, err := rpc.DialDirectGRPC(ctx, host, logger, dialOpts...)
	if err != nil {
		return conn, err
	}

	// Immediately invoke Authenticate (that would normally only be invoked upon the first
	// gRPC request). If Authenticate succeeds, the WithAccessTokenHandler defined above
	// will cache the returned JWT. If it fails, we attempt to create a connection with the
	// currently-cached JWT.
	authenticator, ok := conn.(rpc.ClientConnAuthenticator)
	if !ok {
		// Some tests create connections to a fake app without cloud credentials, so
		// Authenticate will be unimplemented.
		logger.Debug("connection does not implement Authenticate; returning without trying to cache JWT")
		return conn, nil
	}
	if _, authErr := authenticator.Authenticate(ctx); authErr != nil {
		logger.Warnw("Authenticate against app failed, will use cached JWT", "error", authErr)
		utils.UncheckedError(conn.Close()) // close previous connection; we'll make a new one
		return createConnectionWithCachedJWT(ctx, partID, host, logger, dialOpts...)
	}
	return conn, nil
}

// watchState starts a background worker that subscribes to connectivity state changes on
// the underlying connection and logs when the connection to App is lost or regained. A
// connection is considered lost when its state moves to TransientFailure or Connecting
// and regained when it moves back to Ready. The worker spends its life blocked in
// `WaitForStateChange` and does no polling.
func (ac *AppConn) watchState(host string, logger logging.Logger) {
	ac.connMu.RLock()
	conn := ac.conn
	ac.connMu.RUnlock()

	checker, ok := conn.(grpchelpers.ConnectivityState)
	if !ok {
		logger.Debugw("connection does not support state subscription; will not log lost/regained connections to app",
			"url", host)
		return
	}

	ac.activeBackgroundWorkers.Add(func(ctx context.Context) {
		var offline bool
		state := checker.GetState()
		for {
			stateChanged, err := checker.WaitForStateChange(ctx, state)
			if err != nil {
				logger.CDebugw(ctx, "failed to subscribe to state changes; will not log lost/regained connections to app",
					"error", err.Error())
				return
			}
			if !stateChanged {
				// state did not change and ctx expired; AppConn is closing.
				return
			}
			state = checker.GetState()
			switch {
			case !offline && (state == connectivity.TransientFailure || state == connectivity.Connecting):
				offline = true
				logger.CInfow(ctx, "Lost connection to app", "url", host)
			case offline && state == connectivity.Ready:
				offline = false
				logger.CInfow(ctx, "Regained connection to app", "url", host)
			}
		}
	})
}

// GetState returns the current state of the connection.
func (ac *AppConn) GetState() connectivity.State {
	ac.connMu.RLock()
	conn := ac.conn
	ac.connMu.RUnlock()

	checker, ok := conn.(grpchelpers.ConnectivityState)
	if !ok {
		return connectivity.Connecting
	}
	return checker.GetState()
}

// WaitForStateChange blocks until the connectivity state of the underlying connection
// changes from sourceState or ctx expires, returning true in the former case and false in
// the latter. If the underlying connection is nil or does not support state subscription,
// it returns false and an error.
func (ac *AppConn) WaitForStateChange(ctx context.Context, sourceState connectivity.State) (bool, error) {
	ac.connMu.RLock()
	conn := ac.conn
	ac.connMu.RUnlock()

	checker, ok := conn.(grpchelpers.ConnectivityState)
	if !ok {
		return false, errors.New("underlying connection does not allow waiting for state change")
	}
	return checker.WaitForStateChange(ctx, sourceState)
}

// Close attempts to close the underlying connection and stops background workers (dialing attempts and state watching).
func (ac *AppConn) Close() error {
	ac.activeBackgroundWorkers.Stop()

	return ac.ReconfigurableClientConn.Close()
}
