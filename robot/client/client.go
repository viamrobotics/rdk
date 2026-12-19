// Package client contains a gRPC based robot.Robot client.
package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fullstorydev/grpcurl"
	grpc_retry "github.com/grpc-ecosystem/go-grpc-middleware/retry"
	"github.com/jhump/protoreflect/desc"
	"github.com/jhump/protoreflect/grpcreflect"
	"github.com/samber/lo"
	"github.com/viamrobotics/webrtc/v3"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"go.opentelemetry.io/otel/propagation"
	otlpv1 "go.opentelemetry.io/proto/otlp/trace/v1"
	"go.uber.org/multierr"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	datasyncpb "go.viam.com/api/app/datasync/v1"
	commonpb "go.viam.com/api/common/v1"
	pb "go.viam.com/api/robot/v1"
	"go.viam.com/utils"
	"go.viam.com/utils/protoutils"
	"go.viam.com/utils/rpc"
	"go.viam.com/utils/trace"
	googlegrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	reflectpb "google.golang.org/grpc/reflection/grpc_reflection_v1alpha"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"go.viam.com/rdk/cloud"
	"go.viam.com/rdk/config"
	"go.viam.com/rdk/grpc"
	"go.viam.com/rdk/logging"
	modulestatus "go.viam.com/rdk/module/status"
	"go.viam.com/rdk/operation"
	"go.viam.com/rdk/pointcloud"
	rprotoutils "go.viam.com/rdk/protoutils"
	"go.viam.com/rdk/referenceframe"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/robot"
	"go.viam.com/rdk/robot/framesystem"
	"go.viam.com/rdk/robot/packages"
	"go.viam.com/rdk/session"
	"go.viam.com/rdk/spatialmath"
	"go.viam.com/rdk/tunnel"
	"go.viam.com/rdk/utils/contextutils"
	viammetadata "go.viam.com/rdk/utils/contextutils/metadata"
	nc "go.viam.com/rdk/web/networkcheck"
)

var (
	// ErrMissingClientRegistration is used when there is no resource client registered for the API.
	ErrMissingClientRegistration = errors.New("resource client registration doesn't exist")

	// errUnimplemented is used for any unimplemented methods that should
	// eventually be implemented server side or faked client side.
	errUnimplemented = errors.New("unimplemented")

	// errRobotClientClosed is set as the cancellation cause of backgroundCtx when the
	// client is closed, so in-flight requests can surface it instead of a bare
	// context.Canceled.
	errRobotClientClosed = errors.New("robot client is closed")

	// defaultResourcesTimeout is the default timeout for each call made while getting
	// resources, applied per call rather than across the set.
	defaultResourcesTimeout = 5 * time.Second

	// localFallbackDialTimeout bounds the direct gRPC dial attempted after a WebRTC dial fails with
	// NotFound. It covers an mDNS lookup (up to a second per candidate) as well as the dial itself.
	localFallbackDialTimeout = 8 * time.Second

	// latencyPingNum controls the amount of times a gRPC request will be sent to the server
	// to measure the latency of the connection. The latency is only measured in case
	// WithNetworkStats option is specified by the client.
	latencyPingNum = 5

	// latencyWarningThresholdMs is a measurment (in ms) that determines when a client gets a
	// warning about their average latency.
	latencyWarningThresholdMs = 1000.0
)

// RobotClient satisfies the robot.Robot interface through a gRPC based
// client conforming to the robot.proto contract.
type RobotClient struct {
	resource.Named
	remoteName  string
	address     string
	dialOptions []rpc.DialOption

	// resourceRPCAPIs is guarded behind an atomic pointer instead of mu. This is because
	// safety-monitoring logic in viam-server needs to access this field for remote clients
	// on every incoming gRPC request. We do not want to wait for background work like
	// Refresh (which holds mu) to complete before accessing this field. The field is
	// unlikely to change during the lifetime of a client, so getting an outdated value here
	// is completely acceptable.
	resourceRPCAPIs atomic.Pointer[[]resource.RPCAPI]

	mu                       sync.RWMutex
	resourceNames            []resource.Name
	machineState             robot.MachineState
	resourceClients          map[resource.Name]resource.Resource
	remoteNameMap            map[resource.Name]resource.Name
	changeChan               chan bool
	notifyParent             func()
	conn                     grpc.ReconfigurableClientConn
	client                   pb.RobotServiceClient
	refClient                *grpcreflect.Client
	connected                atomic.Bool
	rpcSubtypesUnimplemented bool
	withoutRPCSubtypes       bool
	resourcesTimeout         time.Duration

	// forwardCaller is fixed for the client's lifetime; a config change re-dials the remote.
	forwardCaller bool

	// reconnectSignal wakes the background connection loop to health-check immediately instead of
	// waiting for its next periodic tick. Buffered to one; needs no lock.
	reconnectSignal chan struct{}

	activeBackgroundWorkers sync.WaitGroup
	backgroundCtx           context.Context
	backgroundCtxCancel     context.CancelCauseFunc
	logger                  logging.Logger

	// sessions
	sessionsDisabled bool

	sessionMu                sync.RWMutex
	sessionsSupported        *bool // when nil, we have not yet checked
	currentSessionID         string
	sessionHeartbeatInterval time.Duration

	heartbeatWorkers   sync.WaitGroup
	heartbeatCtx       context.Context
	heartbeatCtxCancel func()

	// If we ever connect to a server using webrtc, we want all subsequent connections to force
	// webrtc. Some operations such as video streaming are much more performant when using
	// webrtc. We don't want a network disconnect to result in reconnecting over tcp such that
	// performance would be impacted.
	serverIsWebrtcEnabled bool

	pc         *webrtc.PeerConnection
	sharedConn *grpc.SharedConn
}

// GetResource implements resource.Provider for a RobotClient by looking up a resource by name.
func (rc *RobotClient) GetResource(name resource.Name) (resource.Resource, error) {
	return rc.ResourceByName(name)
}

// RemoteTypeName is the type name used for a remote. This is for internal use.
const RemoteTypeName = string("remote")

// RemoteAPI is the fully qualified API for a remote. This is for internal use.
var RemoteAPI = resource.APINamespaceRDK.WithType(RemoteTypeName).WithSubtype("")

// Reconfigure always returns an unsupported error.
func (rc *RobotClient) Reconfigure(ctx context.Context, deps resource.Dependencies, conf resource.Config) error {
	return errors.New("unsupported")
}

// exemptFromConnectionCheck lists the gRPC methods handleUnaryDisconnect invokes without first
// asserting rc.connected. They run before the robot connection is established: the signaling and
// auth methods are the ones to bring the connection up so shouldn't fail on no connection.
var exemptFromConnectionCheck = map[string]bool{
	"/proto.rpc.webrtc.v1.SignalingService/Call":                     true,
	"/proto.rpc.webrtc.v1.SignalingService/CallUpdate":               true,
	"/proto.rpc.webrtc.v1.SignalingService/OptionalWebRTCConfig":     true,
	"/proto.rpc.webrtc.v1.SignalingService/ReportConnectionMetadata": true,
	"/proto.rpc.v1.AuthService/Authenticate":                         true,
	"/proto.rpc.v1.ExternalAuthService/AuthenticateTo":               true,
}

func skipConnectionCheck(method string) bool {
	return exemptFromConnectionCheck[method]
}

// TODO(RSDK-9333): Better account for possible gRPC interaction errors
// and transform them appropriately.
//
// NOTE(benjirewis): I believe gRPC interactions can fail in
// three broad ways, each with one to three error paths:
//
//  1. Creation of stream
//     a. `rpc.ErrDisconnected` returned due to underlying channel closure
//  2. Sending of headers/message representing request
//     a. Proto marshal failure
//     b. `io.ErrClosedPipe` due to write to a closed socket
//     c. Possible SCTP errors `ErrStreamClosed` and `ErrOutboundPacketTooLarge`
//  3. Receiving of response
//     a. Proto unmarshal failure
//     b. `io.EOF` due to reading from a closed socket
//     c. Context deadline exceeded due to timeout
//     d. Context canceled due to client cancelation
//
// Ideally, these paths would all be represented in a single error type that a
// Golang SDK user could treat as one error, and we could examine the message
// of the error to see _where_ exactly the failure was in the interaction.
func isDisconnectedError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, rpc.ErrDisconnected) ||
		strings.Contains(err.Error(), io.ErrClosedPipe.Error()) ||
		// A call made on a gRPC ClientConn that was closed locally returns grpc.ErrClientConnClosing:
		// codes.Canceled "grpc: the client connection is closing". Match the message, not the sentinel
		// (which is deprecated) or a bare Canceled (which would swallow real caller cancellations), so
		// callers get a retryable Unavailable rather than a Canceled that reads like caller cancelation.
		strings.Contains(err.Error(), "the client connection is closing")
}

func (rc *RobotClient) notConnectedToRemoteError() error {
	return fmt.Errorf("not connected to remote robot at %s", rc.address)
}

func isResourceExhaustedError(err error) bool {
	if err == nil {
		return false
	}
	for _, e := range multierr.Errors(err) {
		if status.Code(e) == codes.ResourceExhausted {
			return true
		}
	}
	return false
}

// signalReconnectCheck nudges the background connection loop to health-check now rather than at its
// next periodic tick. A failed data-path call is the earliest evidence the transport died; without
// this the loop would not notice until checkConnectedEvery elapses. The send is non-blocking and the
// channel is buffered to one, so a burst of failing calls coalesces into a single wakeup rather than
// a reconnect storm.
func (rc *RobotClient) signalReconnectCheck() {
	// Only signal on the connected->disconnected edge. Once the loop has marked us disconnected it is
	// already retrying on its own reconnectEvery cadence; re-signaling per failed call would wake it
	// every call and defeat that throttle, turning a sustained outage into a reconnect storm.
	if !rc.connected.Load() {
		return
	}
	select {
	case rc.reconnectSignal <- struct{}{}:
	default:
	}
}

func (rc *RobotClient) handleUnaryDisconnect(
	ctx context.Context,
	method string,
	req, reply interface{},
	cc *googlegrpc.ClientConn,
	invoker googlegrpc.UnaryInvoker,
	opts ...googlegrpc.CallOption,
) error {
	if skipConnectionCheck(method) {
		return invoker(ctx, method, req, reply, cc, opts...)
	}

	if err := rc.checkConnected(); err != nil {
		rc.Logger().CDebugw(ctx, "connection is down, skipping method call", "method", method)
		return status.Error(codes.Unavailable, err.Error())
	}

	err := invoker(ctx, method, req, reply, cc, opts...)
	// we might lose connection before our background check detects it - in this case we
	// should still surface a helpful error message.
	if isDisconnectedError(err) {
		rc.signalReconnectCheck()
		return status.Error(codes.Unavailable, rc.notConnectedToRemoteError().Error())
	}
	return err
}

type handleDisconnectClientStream struct {
	googlegrpc.ClientStream
	*RobotClient
}

func (cs *handleDisconnectClientStream) RecvMsg(m interface{}) error {
	if err := cs.RobotClient.checkConnected(); err != nil {
		return status.Error(codes.Unavailable, err.Error())
	}

	// we might lose connection before our background check detects it - in this case we
	// should still surface a helpful error message.
	err := cs.ClientStream.RecvMsg(m)
	if isDisconnectedError(err) {
		cs.RobotClient.signalReconnectCheck()
		return status.Error(codes.Unavailable, cs.RobotClient.notConnectedToRemoteError().Error())
	}

	return err
}

func (rc *RobotClient) handleStreamDisconnect(
	ctx context.Context,
	desc *googlegrpc.StreamDesc,
	cc *googlegrpc.ClientConn,
	method string,
	streamer googlegrpc.Streamer,
	opts ...googlegrpc.CallOption,
) (googlegrpc.ClientStream, error) {
	if skipConnectionCheck(method) {
		return streamer(ctx, desc, cc, method, opts...)
	}

	if err := rc.checkConnected(); err != nil {
		rc.Logger().CDebugw(ctx, "connection is down, skipping method call", "method", method)
		return nil, status.Error(codes.Unavailable, err.Error())
	}

	cs, err := streamer(ctx, desc, cc, method, opts...)
	// we might lose connection before our background check detects it - in this case we
	// should still surface a helpful error message.
	if isDisconnectedError(err) {
		rc.signalReconnectCheck()
		return nil, status.Error(codes.Unavailable, rc.notConnectedToRemoteError().Error())
	}
	return &handleDisconnectClientStream{cs, rc}, err
}

// New constructs a new RobotClient that is served at the given address. The given
// context can be used to cancel the operation.
func New(ctx context.Context, address string, clientLogger logging.ZapCompatibleLogger, opts ...RobotClientOption) (*RobotClient, error) {
	logger := logging.FromZapCompatible(clientLogger)
	var rOpts robotClientOpts

	for _, opt := range opts {
		opt.apply(&rOpts)
	}

	if rOpts.withNetworkStats {
		nc.RunNetworkChecks(ctx, logger, false /* !continueRunningTests */)
	}

	backgroundCtx, backgroundCtxCancel := context.WithCancelCause(context.Background())
	heartbeatCtx, heartbeatCtxCancel := context.WithCancel(context.Background())

	rc := &RobotClient{
		Named:               resource.NewName(RemoteAPI, rOpts.remoteName).AsNamed(),
		remoteName:          rOpts.remoteName,
		address:             address,
		backgroundCtx:       backgroundCtx,
		backgroundCtxCancel: backgroundCtxCancel,
		logger:              logger,
		dialOptions:         rOpts.dialOptions,
		notifyParent:        nil,
		reconnectSignal:     make(chan struct{}, 1),
		conn:                grpc.ReconfigurableClientConn{Logger: logger},
		resourceClients:     make(map[resource.Name]resource.Resource),
		remoteNameMap:       make(map[resource.Name]resource.Name),
		sessionsDisabled:    rOpts.disableSessions,
		heartbeatCtx:        heartbeatCtx,
		heartbeatCtxCancel:  heartbeatCtxCancel,
		withoutRPCSubtypes:  rOpts.withoutRPCSubtypes,
		resourcesTimeout:    defaultResourcesTimeout,
		forwardCaller:       rOpts.forwardCaller,
	}
	if rOpts.resourcesTimeout != nil && *rOpts.resourcesTimeout > 0 {
		rc.resourcesTimeout = *rOpts.resourcesTimeout
	}

	otelStatsHandler := otelgrpc.NewClientHandler(
		otelgrpc.WithTracerProvider(trace.GetProvider()),
		otelgrpc.WithPropagators(propagation.TraceContext{}),
	)

	// interceptors are applied in order from first to last
	rc.dialOptions = append(
		rc.dialOptions,
		rpc.WithUnaryClientInterceptor(contextutils.ContextWithMetadataUnaryClientInterceptor),
		// error handling
		rpc.WithUnaryClientInterceptor(rc.handleUnaryDisconnect),
		rpc.WithStreamClientInterceptor(rc.handleStreamDisconnect),
		// sessions
		rpc.WithUnaryClientInterceptor(grpc_retry.UnaryClientInterceptor()),
		rpc.WithStreamClientInterceptor(grpc_retry.StreamClientInterceptor()),
		rpc.WithUnaryClientInterceptor(rc.sessionUnaryClientInterceptor),
		rpc.WithStreamClientInterceptor(rc.sessionStreamClientInterceptor),
		// operations
		rpc.WithUnaryClientInterceptor(operation.UnaryClientInterceptor),
		rpc.WithStreamClientInterceptor(operation.StreamClientInterceptor),
		rpc.WithUnaryClientInterceptor(logging.UnaryClientInterceptor),
		// sending version metadata
		rpc.WithUnaryClientInterceptor(unaryClientInterceptor()),
		rpc.WithStreamClientInterceptor(streamClientInterceptor()),
		// sending traces across the network
		rpc.WithDialStatsHandler(otelStatsHandler),
		// arbitrary client-to-server metadata
		rpc.WithUnaryClientInterceptor(viammetadata.ViamClientToServerMetadataUnaryClientInterceptor),
		rpc.WithStreamClientInterceptor(viammetadata.ViamClientToServerMetadataStreamClientInterceptor),
	)

	if rOpts.forwardCaller {
		rc.dialOptions = append(rc.dialOptions,
			rpc.WithUnaryClientInterceptor(grpc.ProxyCallerUnaryClientInterceptor(rOpts.remoteName)),
			rpc.WithStreamClientInterceptor(grpc.ProxyCallerStreamClientInterceptor(rOpts.remoteName)),
		)
	}

	// If we're a client running as part of a module, we annotate our requests with our module
	// name. That way the receiver (e.g: viam-server) can execute logic based on where a request
	// came from. Such as knowing what WebRTC connection to add a video track to.
	if rOpts.modName != "" {
		inter := &grpc.ModInterceptors{ModName: rOpts.modName}
		rc.dialOptions = append(rc.dialOptions, rpc.WithUnaryClientInterceptor(inter.UnaryClientInterceptor))
	}

	numAttempts := 3
	if rOpts.initialConnectionAttempts != nil {
		numAttempts = *rOpts.initialConnectionAttempts
	}

	if numAttempts == 0 {
		numAttempts = -1
	}

	for {
		if err := rc.Connect(ctx); err != nil {
			numAttempts--
			if numAttempts == 0 {
				return nil, err
			}
		} else {
			break
		}
	}

	// If running in a testing environment, wait for machine to report a state of
	// running. We often establish connections in tests and expect resources to
	// be immediately available once the web service has started; resources will
	// not be available when the machine is still initializing.
	//
	// It is expected that golang SDK users will handle lack of resource
	// availability due to the machine being in an initializing state themselves.
	//
	// Allow this behavior to be turned off in some tests that specifically want
	// to examine the behavior of a machine in an initializing state through the
	// use of a per-client option.
	if testing.Testing() && !rOpts.doNotWaitForRunning {
		for {
			if ctx.Err() != nil {
				return nil, multierr.Combine(ctx.Err(), rc.conn.Close())
			}

			mStatus, err := rc.MachineStatus(ctx)
			if err != nil {
				// Allow for MachineStatus to not be injected/implemented in some tests.
				if status.Code(err) == codes.Unimplemented {
					break
				}
				// Ignore error from Close and just return original machine status error.
				utils.UncheckedError(rc.conn.Close())
				return nil, err
			}

			if mStatus.State == robot.StateRunning {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
	}

	// if withNetworkStats is set, there are latencyPingNum gRPC requests sent to the server
	// to measure the average latency of the connection, which is then logged to the user.
	if rOpts.withNetworkStats {
		totalTime := 0.0
		for range latencyPingNum {
			startTime := time.Now()
			// GetOperations is used because app.viam.com's "Control" tab measures latency this way.
			_, err := rc.client.GetOperations(ctx, &pb.GetOperationsRequest{})
			if err != nil {
				rc.Logger().CDebug(ctx, fmt.Sprintf("gRPC request failed with error: %e during latency checks", err))
				continue
			}
			timeElapsed := time.Since(startTime).Milliseconds()
			totalTime += float64(timeElapsed)
		}
		avgTime := totalTime / float64(latencyPingNum)
		if avgTime < 1.0 {
			rc.Logger().CInfo(ctx, "average connection latency is < 1ms")
		} else {
			rc.Logger().CInfo(ctx, fmt.Sprintf("average connection latency is %.2f ms", avgTime))
			if avgTime > latencyWarningThresholdMs {
				rc.Logger().CWarn(ctx, fmt.Sprintf("average latency is higher than %.0f ms", latencyWarningThresholdMs))
			}
		}
	}

	// refresh once to hydrate the robot.
	if !rOpts.skipInitialRefresh {
		if err := rc.Refresh(ctx); err != nil {
			return nil, multierr.Combine(err, rc.conn.Close())
		}
	}

	var refreshTime time.Duration
	if rOpts.refreshEvery == nil {
		refreshTime = 10 * time.Second
	} else {
		refreshTime = *rOpts.refreshEvery
	}
	var checkConnectedTime time.Duration
	if rOpts.checkConnectedEvery == nil {
		checkConnectedTime = 10 * time.Second
	} else {
		checkConnectedTime = *rOpts.checkConnectedEvery
	}
	var reconnectTime time.Duration
	if rOpts.reconnectEvery == nil {
		reconnectTime = 1 * time.Second
	} else {
		reconnectTime = *rOpts.reconnectEvery
	}

	if checkConnectedTime > 0 && reconnectTime > 0 {
		refresh := checkConnectedTime == refreshTime
		rc.activeBackgroundWorkers.Add(1)
		utils.ManagedGo(func() {
			rc.checkConnection(backgroundCtx, checkConnectedTime, reconnectTime, refresh)
		}, rc.activeBackgroundWorkers.Done)

		// If checkConnection() is running refresh, there is no need to create a separate
		// RefreshEvery thread, so end the function here.
		if refresh {
			return rc, nil
		}
	}

	if refreshTime > 0 {
		rc.activeBackgroundWorkers.Add(1)
		utils.ManagedGo(func() {
			rc.RefreshEvery(backgroundCtx, refreshTime)
		}, rc.activeBackgroundWorkers.Done)
	}
	return rc, nil
}

// SetParentNotifier set the notifier function, robot client will use that the relay changes.
func (rc *RobotClient) SetParentNotifier(f func()) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	rc.notifyParent = f
}

// Connected exposes whether a robot client is connected to the remote.
func (rc *RobotClient) Connected() bool {
	return rc.connected.Load()
}

// ForwardCaller reports whether calls proxied directly to this remote must carry the caller
// chain. See WithForwardCaller.
func (rc *RobotClient) ForwardCaller() bool {
	return rc.forwardCaller
}

// WebRTCStats returns the stats report for the underlying WebRTC peer
// connection. Returns nil if the client is not connected via WebRTC.
func (rc *RobotClient) WebRTCStats() webrtc.StatsReport {
	pc := rc.conn.PeerConn()
	if pc == nil {
		return nil
	}
	return pc.GetStats()
}

// Changed watches for whether the remote has changed.
func (rc *RobotClient) Changed() <-chan bool {
	rc.mu.Lock()
	defer rc.mu.Unlock()

	if rc.changeChan == nil {
		rc.changeChan = make(chan bool)
	}
	return rc.changeChan
}

// Connect will close any existing connection and try to reconnect to the remote.
func (rc *RobotClient) Connect(ctx context.Context) error {
	if err := rc.connectWithLock(ctx); err != nil {
		return err
	}
	rc.Logger().CInfow(ctx, "successfully (re)connected to remote at address", "address", rc.address)
	if rc.notifyParent != nil {
		rc.notifyParent()
		rc.Logger().CDebugw(ctx, "successfully notified parent after (re)connection", "address", rc.address)
	}
	return nil
}

// dialUnreachableErr reports whether a direct gRPC dial failed only because the machine could not
// be reached - it timed out, or mDNS turned up no candidate. Which one comes back depends on
// whether mDNS ran, so either alone qualifies; any other error in the chain is one the caller
// needs to see.
func dialUnreachableErr(err error) bool {
	errs := multierr.Errors(err)
	if len(errs) == 0 {
		return false
	}
	for _, e := range errs {
		if !errors.Is(e, context.DeadlineExceeded) && !errors.Is(e, rpc.ErrMDNSNoCandidatesFound) {
			return false
		}
	}
	return true
}

func (rc *RobotClient) connectWithLock(ctx context.Context) error {
	rc.mu.Lock()
	defer rc.mu.Unlock()

	// The benign "already closing" status on the connection we're discarding must not abort the
	// reconnect. Any other Close error is unexpected: log it but abort since we don't know yet what it
	// implies.
	if err := rc.conn.Close(); err != nil && !isDisconnectedError(err) {
		rc.logger.CWarnw(ctx, "unexpected error closing stale connection before reconnect", "error", err)
		return err
	}

	// Try forcing a webrtc connection.
	dialOptionsWebRTCOnly := make([]rpc.DialOption, len(rc.dialOptions)+1)
	// Put our "disable GRPC" option in front and the user input values at the end. This ensures
	// user inputs take precedence.
	copy(dialOptionsWebRTCOnly[1:], rc.dialOptions)
	dialOptionsWebRTCOnly[0] = rpc.WithDisableDirectGRPC()

	dialLogger := rc.logger.Sublogger("networking")
	conn, err := grpc.Dial(ctx, rc.address, dialLogger, dialOptionsWebRTCOnly...)
	if err == nil {
		// If we succeed with a webrtc connection, flip the `serverIsWebrtcEnabled` to force all future
		// connections to use webrtc.
		if !rc.serverIsWebrtcEnabled {
			rc.logger.Info("A WebRTC connection was made to the robot.",
				"Reconnects will disallow direct gRPC connections.")
			rc.serverIsWebrtcEnabled = true
		}
	} else if !rc.serverIsWebrtcEnabled {
		// If we failed to connect via webrtc and* we've never previously connected over webrtc, try
		// to connect with a grpc over a tcp connection.
		//
		// Put our "force GRPC" option in front and the user input values at the end. This ensures
		// user inputs take precedence.
		dialOptionsGRPCOnly := make([]rpc.DialOption, len(rc.dialOptions)+2)
		copy(dialOptionsGRPCOnly[2:], rc.dialOptions)
		dialOptionsGRPCOnly[0] = rpc.WithForceDirectGRPC()

		// Using `WithForceDirectGRPC` disables mdns lookups. This is not the same behavior as a
		// webrtc dial which will* fallback to a direct grpc connection with* the mdns address. So
		// we add this flag to partially override the above override.
		dialOptionsGRPCOnly[1] = rpc.WithDialMulticastDNSOptions(rpc.DialMulticastDNSOptions{Disable: false})

		// A NotFound from the WebRTC dial means signaling is reachable but the machine is not
		// registered with it, leaving only a local route - and a local dial that works, works fast.
		// Past that, the dial is just retrying an unreachable address until the default deadline.
		grpcCtx := ctx
		if status.Code(err) == codes.NotFound {
			var cancel context.CancelFunc
			grpcCtx, cancel = context.WithTimeout(ctx, localFallbackDialTimeout)
			defer cancel()
		}

		grpcConn, grpcErr := grpc.Dial(grpcCtx, rc.address, dialLogger, dialOptionsGRPCOnly...)
		if grpcErr == nil {
			conn = grpcConn
			err = nil
		} else {
			switch {
			// Signaling is reachable but the machine is not registered with it, and it is not on
			// our network either. The WebRTC error already says the machine is offline; the dial
			// error only adds noise.
			case status.Code(err) == codes.NotFound && dialUnreachableErr(grpcErr):
				return err
			// Signaling was not reachable at all, so the client itself is likely offline. Say so
			// rather than returning a chain of timeouts.
			case errors.Is(err, context.DeadlineExceeded) && dialUnreachableErr(grpcErr):
				const connTimeoutURL = "https://docs.viam.com/monitor/common-errors/#conn-time-out"
				return fmt.Errorf("failed to connect to machine within time limit. check network connection, whether the viam-server is running, " +
					"and try again. see " + connTimeoutURL + " for troubleshooting steps")
			default:
				err = multierr.Combine(err, grpcErr)
			}
		}
	}
	if err != nil {
		return err
	}

	client := pb.NewRobotServiceClient(conn)

	refClient := grpcreflect.NewClientV1Alpha(rc.backgroundCtx, reflectpb.NewServerReflectionClient(conn))

	rc.conn.ReplaceConn(conn)
	rc.client = client
	rc.refClient = refClient
	rc.connected.Store(true)
	if len(rc.resourceClients) != 0 {
		if err := rc.updateResources(ctx); err != nil {
			return err
		}
	}

	if rc.changeChan != nil {
		rc.changeChan <- true
	}
	return nil
}

func (rc *RobotClient) updateResourceClients(ctx context.Context) error {
	activeResources := make(map[resource.Name]bool)

	for _, name := range rc.resourceNames {
		activeResources[name] = true
	}

	for resourceName, client := range rc.resourceClients {
		// check if no longer an active resource
		if !activeResources[resourceName] {
			rc.logger.Infow("Removing resource from remote client", "resourceName", resourceName.String())
			if err := client.Close(ctx); err != nil {
				rc.Logger().CError(ctx, err)
				continue
			}
			delete(rc.resourceClients, resourceName)
		}
	}

	return nil
}

// checkConnection either checks if the client is still connected, or attempts to reconnect to the remote.
func (rc *RobotClient) checkConnection(ctx context.Context, checkEvery, reconnectEvery time.Duration, refresh bool) {
	for {
		var waitTime time.Duration
		if rc.connected.Load() {
			waitTime = checkEvery
		} else {
			if reconnectEvery != 0 {
				waitTime = reconnectEvery
			} else {
				// if reconnectEvery is unset, we will not attempt to reconnect
				return
			}
		}
		timer := time.NewTimer(waitTime)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-rc.reconnectSignal:
			// A data-path call reported a disconnect; check now instead of waiting for the tick.
			timer.Stop()
		case <-timer.C:
		}
		if !rc.connected.Load() {
			rc.Logger().CInfow(ctx, "trying to reconnect to remote at address", "address", rc.address)
			if err := rc.Connect(ctx); err != nil {
				rc.Logger().CErrorw(ctx, "failed to reconnect remote", "error", err, "address", rc.address)
				continue
			}
		} else {
			check := func() error {
				if refresh {
					if err := rc.Refresh(ctx); err != nil {
						return err
					}
				} else {
					if _, _, err := rc.resources(ctx); err != nil {
						return err
					}
				}
				return nil
			}
			var outerError error
			for attempt := 0; attempt < 3; attempt++ {
				err := check()
				if err != nil {
					outerError = err
					// A disconnect is terminal for this cycle, and immediately retrying a
					// rate-limited request would only add load, so stop early in both cases.
					if isDisconnectedError(err) || isResourceExhaustedError(err) {
						break
					}
					// otherwise retry
					continue
				}
				outerError = nil
				break
			}
			if outerError != nil {
				if isResourceExhaustedError(outerError) {
					// The remote is reachable but is rate-limiting our health-check requests.
					// The connection itself is healthy, so do not mark the client disconnected.
					// Doing so would mask the rate limit as a "not connected to remote robot"
					// error and cause needless reconnect churn. ResourceExhausted will surface
					// to callers making requests.
					rc.Logger().CInfow(ctx,
						"connection health checks to remote are failing due to a request rate limit, "+
							"likely caused by a different client or module; leaving connection up",
						"error", outerError,
						"address", rc.address,
					)
					continue
				}
				// Warn rather than error: the reconnect loop usually restores the connection within
				// reconnectEvery, and each failed reconnect attempt is logged as an error.
				rc.Logger().CWarnw(ctx,
					"lost connection to remote",
					"error", outerError,
					"address", rc.address,
					"reconnect_interval", reconnectEvery.Seconds(),
				)
				rc.mu.Lock()
				rc.connected.Store(false)
				// Clear the cached state so a reconnecting remote must positively re-confirm
				// StateRunning before the parent trusts its resource list for removals again. Until
				// then the parent defers, so a remote still rebuilding its resources after a restart
				// doesn't have its dependents torn down.
				rc.machineState = robot.StateUnknown
				if rc.changeChan != nil {
					rc.changeChan <- true
				}

				var notifyParentFn func()
				if rc.notifyParent != nil {
					rc.Logger().CDebugf(ctx, "connection was lost for remote %q", rc.address)
					// RSDK-3670: This callback may ultimately acquire the `robotClient.mu`
					// mutex. Execute the function after releasing the mutex.
					notifyParentFn = rc.notifyParent
				}
				rc.mu.Unlock()
				if notifyParentFn != nil {
					notifyParentFn()
				}
			}
		}
	}
}

// Close closes the underlying client connections to the machine and stops any periodic tasks running in the client.
//
//	err := machine.Close(ctx.Background())
func (rc *RobotClient) Close(ctx context.Context) error {
	rc.backgroundCtxCancel(errRobotClientClosed)
	rc.activeBackgroundWorkers.Wait()
	if rc.changeChan != nil {
		close(rc.changeChan)
		rc.changeChan = nil
	}
	rc.refClient.Reset()
	rc.heartbeatCtxCancel()
	rc.heartbeatWorkers.Wait()
	return rc.conn.Close()
}

func (rc *RobotClient) checkConnected() error {
	if !rc.connected.Load() {
		return rc.notConnectedToRemoteError()
	}
	return nil
}

// RefreshEvery refreshes the machine on the interval given by every until the
// given context is done.
func (rc *RobotClient) RefreshEvery(ctx context.Context, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		if !utils.SelectContextOrWaitChan(ctx, ticker.C) {
			return
		}
		if err := rc.Refresh(ctx); err != nil {
			// we want to keep refreshing and hopefully the ticker is not
			// too fast so that we do not thrash.
			rc.Logger().CErrorw(ctx, "failed to refresh resources from remote", "error", err)
		}
	}
}

// RemoteByName returns a remote machine by name. It is assumed to exist on the
// other end. Right now this method is unimplemented.
func (rc *RobotClient) RemoteByName(name string) (robot.Robot, bool) {
	panic(errUnimplemented)
}

// ResourceByName returns resource by name.
func (rc *RobotClient) ResourceByName(name resource.Name) (resource.Resource, error) {
	if err := rc.checkConnected(); err != nil {
		return nil, err
	}

	// if the request is for the public framesystem,
	// return the robot client since it implements framesystem
	if name == framesystem.PublicServiceName {
		return rc, nil
	}

	rc.mu.RLock()

	// see if a remote name matches the name if so then return the remote client
	if val, ok := rc.remoteNameMap[name]; ok {
		name = val
	}
	if client, ok := rc.resourceClients[name]; ok {
		rc.mu.RUnlock()
		return client, nil
	}
	rc.mu.RUnlock()

	rc.mu.Lock()
	defer rc.mu.Unlock()
	// another check, this one with a stricter lock
	if client, ok := rc.resourceClients[name]; ok {
		return client, nil
	}

	// Before adding a new resource, resolve the APIs advertised under this bare name. Exactly one is an
	// ordinary resource; more than one is a composite.
	apis := rc.apisSharingNameLocked(name)
	switch {
	case len(apis) == 0:
		return nil, resource.NewNotFoundError(name)
	case len(apis) > 1:
		// A composite. A specific-API lookup returns that API's sub-client so typed helpers keep
		// working; an api-less lookup returns the one resource.MultiAPIResource handle over all
		// sub-clients.
		if name.API != (resource.API{}) {
			if !slices.Contains(apis, name.API) {
				return nil, resource.NewNotFoundError(name)
			}
			return rc.getOrCreateClientLocked(name)
		}
		return rc.newCompositeLocked(name, apis)
	default:
		// Exactly one API is advertised under this name.
		if name.API == (resource.API{}) {
			return rc.getOrCreateClientLocked(resource.Name{API: apis[0], Remote: name.Remote, Name: name.Name})
		}
		if name.API != apis[0] {
			return nil, resource.NewNotFoundError(name)
		}
		return rc.getOrCreateClientLocked(name)
	}
}

// ResourceBySimpleName returns the resource advertised under the given simple (API-less) name. A
// composite resolves to its one MultiAPIResource handle, an ordinary resource to itself.
func (rc *RobotClient) ResourceBySimpleName(name string) (resource.Resource, error) {
	return rc.ResourceByName(resource.SimpleName(name))
}

// apisSharingNameLocked returns every distinct API advertised under the given bare name (and remote),
// sorted for a deterministic canonical API (apis[0]). More than one means the name is a composite.
// Callers must hold rc.mu.
func (rc *RobotClient) apisSharingNameLocked(name resource.Name) []resource.API {
	seen := map[resource.API]bool{}
	var apis []resource.API
	for _, known := range rc.resourceNames {
		if known.Name == name.Name && known.Remote == name.Remote && !seen[known.API] {
			seen[known.API] = true
			apis = append(apis, known.API)
		}
	}
	resource.SortAPIs(apis)
	return apis
}

// getOrCreateClientLocked returns the cached per-API client for name, creating and caching it if
// absent. Callers must hold rc.mu.
func (rc *RobotClient) getOrCreateClientLocked(name resource.Name) (resource.Resource, error) {
	if client, ok := rc.resourceClients[name]; ok {
		return client, nil
	}
	client, err := rc.createClient(name)
	if err != nil {
		return nil, err
	}
	rc.resourceClients[name] = client
	return client, nil
}

// newCompositeLocked assembles one resource.MultiAPIResource as a thin view over the per-API sub-clients
// for a bare composite name. Each sub-client is cached under its own API name (so it is created and
// closed once by updateResourceClients) and is typed where the API is known, else a
// grpc.NewForeignResource passthrough. Callers must hold rc.mu.
func (rc *RobotClient) newCompositeLocked(name resource.Name, apis []resource.API) (resource.Resource, error) {
	byAPI := make(map[resource.API]resource.Resource, len(apis))
	for _, api := range apis {
		sub, err := rc.getOrCreateClientLocked(name.AsAPI(api))
		if err != nil {
			return nil, err
		}
		byAPI[api] = sub
	}
	return resource.NewMultiAPIResource(name.AsAPI(apis[0]), byAPI), nil
}

func (rc *RobotClient) createClient(name resource.Name) (resource.Resource, error) {
	apiInfo, ok := resource.LookupGenericAPIRegistration(name.API)
	if !ok || apiInfo.RPCClient == nil {
		return grpc.NewForeignResource(name, rc.getClientConn()), nil
	}
	logger := rc.Logger().Sublogger(resource.RemoveRemoteName(name).ShortName())
	return apiInfo.RPCClient(rc.backgroundCtx, rc.getClientConn(), rc.remoteName, name, logger)
}

// resourcesCallCtx bounds one call, so a slow call cannot eat the time the next one needs.
//
// RSDK-5356: never bound in tests. They run in parallel, and a pause longer than the
// timeout surfaces context errors out of client.New and remote logic.
func (rc *RobotClient) resourcesCallCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	if testing.Testing() {
		return ctx, func() {}
	}
	return contextutils.ContextWithTimeoutIfNoDeadline(ctx, rc.resourcesTimeout)
}

func (rc *RobotClient) resources(ctx context.Context) ([]resource.Name, []resource.RPCAPI, error) {
	namesCtx, cancel := rc.resourcesCallCtx(ctx)
	resp, err := rc.client.ResourceNames(namesCtx, &pb.ResourceNamesRequest{})
	cancel()
	if err != nil {
		return nil, nil, err
	}

	resources := make([]resource.Name, 0, len(resp.Resources))
	for _, name := range resp.Resources {
		resources = append(resources, rprotoutils.ResourceNameFromProto(name))
	}

	// Descriptors are only needed to invoke APIs not compiled into this binary; createClient
	// builds everything else from the local registry.
	if rc.withoutRPCSubtypes || rc.rpcSubtypesUnimplemented {
		return resources, nil, nil
	}

	subtypesCtx, cancel := rc.resourcesCallCtx(ctx)
	typesResp, err := rc.client.ResourceRPCSubtypes(subtypesCtx, &pb.ResourceRPCSubtypesRequest{})
	cancel()
	if err != nil {
		if s, ok := status.FromError(err); !(ok && (s.Code() == codes.Unimplemented)) {
			return nil, nil, err
		}
		// prevent future calls to ResourceRPCSubtypes
		rc.rpcSubtypesUnimplemented = true
		return resources, nil, nil
	}

	reflSource := grpcurl.DescriptorSourceFromServer(ctx, rc.refClient)
	resTypes := make([]resource.RPCAPI, 0, len(typesResp.ResourceRpcSubtypes))
	for _, resAPI := range typesResp.ResourceRpcSubtypes {
		symDesc, err := reflSource.FindSymbol(resAPI.ProtoService)
		if err != nil {
			// Note: This happens right now if a client is talking to a main server
			// that has a remote or similarly if a server is talking to a remote that
			// has a remote. This can be solved by either integrating reflection into
			// robot.proto or by overriding the gRPC reflection service to return
			// reflection results from its remotes.
			rc.Logger().
				CDebugw(
					ctx,
					"failed to find symbol for resource API",
					"api", rprotoutils.ResourceNameFromProto(resAPI.Subtype).API.String(),
					"error", err,
				)
			continue
		}
		svcDesc, ok := symDesc.(*desc.ServiceDescriptor)
		if !ok {
			return nil, nil, fmt.Errorf("expected descriptor to be service descriptor but got %T", symDesc)
		}
		resTypes = append(resTypes, resource.RPCAPI{
			API:  rprotoutils.ResourceNameFromProto(resAPI.Subtype).API,
			Desc: svcDesc,
		})
	}

	return resources, resTypes, nil
}

// Refresh manually updates the underlying parts of this machine.
//
//	err := machine.Refresh(ctx)
func (rc *RobotClient) Refresh(ctx context.Context) (err error) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	return rc.updateResources(ctx)
}

func (rc *RobotClient) updateResources(ctx context.Context) error {
	// call metadata service.

	names, rpcAPIs, err := rc.resources(ctx)
	if err != nil && status.Code(err) != codes.Unimplemented {
		return fmt.Errorf("error updating resources: %w", err)
	}

	rc.resourceNames = make([]resource.Name, 0, len(names))
	rc.resourceNames = append(rc.resourceNames, names...)
	rc.resourceRPCAPIs.Store(&rpcAPIs)
	// Cache the machine state until the remote reports running: a running machine does not revert to
	// initializing without reconnecting (which resets machineState), so once running there is nothing
	// to re-poll, keeping the extra GetMachineStatus call off the steady-state refresh. The parent
	// removes resources only once it sees StateRunning, so a transient failure (cached as
	// StateUnknown) safely defers removal rather than risking a spurious teardown.
	if rc.machineState != robot.StateRunning {
		rc.machineState = rc.fetchMachineState(ctx)
	}

	rc.updateRemoteNameMap()

	return rc.updateResourceClients(ctx)
}

// fetchMachineState returns the remote's current machine state. A remote running a viam-server too
// old to implement GetMachineStatus is reported as running, so the parent robot removes its absent
// resources as it would for any running remote. Any other failure is reported as unknown, which the
// parent treats conservatively (it defers removing the remote's absent resources until the state is
// known again, rather than tearing down their local dependents).
func (rc *RobotClient) fetchMachineState(ctx context.Context) robot.MachineState {
	// Deliberately not rc.MachineStatus: it also parses every resource and module status and logs
	// an error for any reported in an unspecified state, which is needless noise when all we want
	// is the top-level state.
	resp, err := rc.client.GetMachineStatus(ctx, &pb.GetMachineStatusRequest{})
	if err != nil {
		if status.Code(err) == codes.Unimplemented {
			return robot.StateRunning
		}
		rc.Logger().CDebugw(ctx, "failed to fetch remote machine state", "error", err)
		return robot.StateUnknown
	}
	switch resp.GetState() {
	case pb.GetMachineStatusResponse_STATE_INITIALIZING:
		return robot.StateInitializing
	case pb.GetMachineStatusResponse_STATE_RUNNING:
		return robot.StateRunning
	case pb.GetMachineStatusResponse_STATE_UNSPECIFIED:
		fallthrough
	default:
		return robot.StateUnknown
	}
}

// MachineState returns the remote's last observed machine state, cached by the client's background
// refresh.
func (rc *RobotClient) MachineState() robot.MachineState {
	rc.mu.RLock()
	defer rc.mu.RUnlock()
	return rc.machineState
}

func (rc *RobotClient) updateRemoteNameMap() {
	tempMap := make(map[resource.Name]resource.Name)
	dupMap := make(map[resource.Name]bool)
	for _, n := range rc.resourceNames {
		if err := n.Validate(); err != nil {
			rc.Logger().Error(err)
			continue
		}
		tempName := resource.RemoveRemoteName(n)
		// If the short name already exists in the map then there is a collision and we make the long name empty.
		if _, ok := tempMap[tempName]; ok {
			dupMap[tempName] = true
		} else {
			tempMap[tempName] = n
		}
	}
	for key := range dupMap {
		delete(tempMap, key)
	}
	rc.remoteNameMap = tempMap
}

// RemoteNames returns the names of all known remotes.
func (rc *RobotClient) RemoteNames() []string {
	return nil
}

// OperationManager returns nil.
func (rc *RobotClient) OperationManager() *operation.Manager {
	return nil
}

// SessionManager returns nil.
func (rc *RobotClient) SessionManager() session.Manager {
	return nil
}

// PackageManager returns nil.
func (rc *RobotClient) PackageManager() packages.Manager {
	return nil
}

// ResourceNames returns a list of all known resource names connected to this machine.
//
//	resource_names := machine.ResourceNames()
func (rc *RobotClient) ResourceNames() []resource.Name {
	if err := rc.checkConnected(); err != nil {
		rc.Logger().Warnw("failed to get remote resource names", "error", err.Error())
		return nil
	}
	rc.mu.RLock()
	defer rc.mu.RUnlock()
	names := make([]resource.Name, 0, len(rc.resourceNames))
	names = append(names, rc.resourceNames...)
	return names
}

// ResourceRPCAPIs returns a list of all known resource APIs.
func (rc *RobotClient) ResourceRPCAPIs() []resource.RPCAPI {
	if err := rc.checkConnected(); err != nil {
		rc.Logger().Warnw("failed to get remote resource types", "error", err)
		return nil
	}

	resourceRPCAPIs := rc.resourceRPCAPIs.Load()
	if resourceRPCAPIs == nil {
		return nil
	}
	return *resourceRPCAPIs
}

// Logger returns the logger being used for this robot.
func (rc *RobotClient) Logger() logging.Logger {
	return rc.logger
}

// GetModelsFromModules  returns the available models from the configured modules on a given machine.
func (rc *RobotClient) GetModelsFromModules(ctx context.Context) ([]resource.ModuleModel, error) {
	resp, err := rc.client.GetModelsFromModules(ctx, &pb.GetModelsFromModulesRequest{})
	if err != nil {
		return nil, err
	}
	protoModels := resp.GetModels()
	models := []resource.ModuleModel{}
	for _, protoModel := range protoModels {
		modelTriplet, err := resource.NewModelFromString(protoModel.Model)
		if err != nil {
			return nil, err
		}
		api, err := resource.NewAPIFromString(protoModel.Api)
		if err != nil {
			return nil, err
		}
		model := resource.ModuleModel{
			ModuleName: protoModel.ModuleName, Model: modelTriplet, API: api,
			FromLocalModule: protoModel.FromLocalModule,
		}
		models = append(models, model)
	}
	return models, nil
}

// FrameSystemConfig  returns the configuration of the frame system of a given machine.
//
//	frameSystem, err := machine.FrameSystemConfig(context.Background(), nil)
func (rc *RobotClient) FrameSystemConfig(ctx context.Context) (*framesystem.Config, error) {
	resp, err := rc.client.FrameSystemConfig(ctx, &pb.FrameSystemConfigRequest{})
	if err != nil {
		return nil, err
	}
	cfgs := resp.GetFrameSystemConfigs()
	result := make([]*referenceframe.FrameSystemPart, 0, len(cfgs))
	for _, cfg := range cfgs {
		part, err := referenceframe.ProtobufToFrameSystemPart(cfg)
		if err != nil {
			return nil, err
		}
		result = append(result, part)
	}
	return &framesystem.Config{Parts: result}, nil
}

// GetPose returns the pose of the specified component in the given destination frame.
func (rc *RobotClient) GetPose(
	ctx context.Context,
	componentName, destinationFrame string,
	supplementalTransforms []*referenceframe.LinkInFrame,
	extra map[string]interface{},
) (*referenceframe.PoseInFrame, error) {
	ext, err := protoutils.StructToStructPb(extra)
	if err != nil {
		return nil, err
	}
	transforms, err := referenceframe.LinkInFramesToTransformsProtobuf(supplementalTransforms)
	if err != nil {
		return nil, err
	}
	resp, err := rc.client.GetPose(ctx, &pb.GetPoseRequest{
		ComponentName:          componentName,
		DestinationFrame:       destinationFrame,
		SupplementalTransforms: transforms,
		Extra:                  ext,
	})
	if err != nil {
		return nil, err
	}
	return referenceframe.ProtobufToPoseInFrame(resp.Pose), nil
}

// TransformPose will transform the pose of the requested poseInFrame to the desired frame in the robot's frame system.
//
//	  import (
//		  "go.viam.com/rdk/referenceframe"
//		  "go.viam.com/rdk/spatialmath"
//	  )
//
//	  baseOrigin := referenceframe.NewPoseInFrame("test-base", spatialmath.NewZeroPose())
//	  movementSensorToBase, err := robot.TransformPose(ctx, baseOrigin, "my-movement-sensor", nil)
func (rc *RobotClient) TransformPose(
	ctx context.Context,
	query *referenceframe.PoseInFrame,
	destination string,
	supplementalTransforms []*referenceframe.LinkInFrame,
) (*referenceframe.PoseInFrame, error) {
	transforms, err := referenceframe.LinkInFramesToTransformsProtobuf(supplementalTransforms)
	if err != nil {
		return nil, err
	}
	resp, err := rc.client.TransformPose(ctx, &pb.TransformPoseRequest{
		Destination:            destination,
		Source:                 referenceframe.PoseInFrameToProtobuf(query),
		SupplementalTransforms: transforms,
	})
	if err != nil {
		return nil, err
	}
	return referenceframe.ProtobufToPoseInFrame(resp.Pose), nil
}

// TransformPointCloud will transform the pointcloud to the desired frame in the robot's frame system.
// Do not move the robot between the generation of the initial pointcloud and the receipt
// of the transformed pointcloud because that will make the transformations inaccurate.
// TODO(RSDK-1197): Rather than having to apply a transform to every point using ApplyOffset,
// implementing the suggested ticket would mean simply adding the transform to a field in the
// point cloud struct, and then returning the updated struct. Would be super fast.
func (rc *RobotClient) TransformPointCloud(ctx context.Context, srcpc pointcloud.PointCloud, srcName, dstName string,
) (pointcloud.PointCloud, error) {
	if dstName == "" {
		dstName = referenceframe.World
	}
	if srcName == "" {
		return nil, errors.New("srcName cannot be empty, must provide name of point cloud origin")
	}
	// get the offset pose from a TransformPose request
	sourceFrameZero := referenceframe.NewPoseInFrame(srcName, spatialmath.NewZeroPose())
	resp, err := rc.client.TransformPose(ctx, &pb.TransformPoseRequest{
		Destination:            dstName,
		Source:                 referenceframe.PoseInFrameToProtobuf(sourceFrameZero),
		SupplementalTransforms: []*commonpb.Transform{},
	})
	if err != nil {
		return nil, err
	}
	transformPose := referenceframe.ProtobufToPoseInFrame(resp.Pose).Pose()
	output := srcpc.CreateNewRecentered(transformPose)
	err = pointcloud.ApplyOffset(srcpc, transformPose, output)
	if err != nil {
		return nil, err
	}
	return output, nil
}

// CurrentInputs returns a map of the current inputs for each component of a machine's frame system
// and a map of statuses indicating which of the machine's components may be actuated through input values.
// Diverges from server-side impl at robot/framesystem/framesystem.go CurrentInputs.
// See https://viam.atlassian.net/browse/RSDK-14393.
func (rc *RobotClient) CurrentInputs(ctx context.Context) (referenceframe.FrameSystemInputs, error) {
	input := make(referenceframe.FrameSystemInputs)
	names := rc.ResourceNames()
	// A composite surfaces once per API under one short name; ask only its frame owner.
	framesystem.SortForFrameOwnership(names)
	for _, name := range names {
		if _, owned := input[name.ShortName()]; owned {
			continue
		}
		res, err := rc.ResourceByName(name)
		if err != nil {
			return nil, err
		}
		if inputEnabled, ok := res.(framesystem.InputEnabled); ok {
			pos, err := inputEnabled.CurrentInputs(ctx)
			if err != nil {
				return nil, err
			}
			input[name.ShortName()] = pos
		}
	}
	return input, nil
}

// StopAll cancels all current and outstanding operations for the machine and stops all actuators and movement.
//
//	err := machine.StopAll(ctx.Background())
func (rc *RobotClient) StopAll(ctx context.Context, extra map[resource.Name]map[string]interface{}) error {
	e := []*pb.StopExtraParameters{}
	for name, params := range extra {
		param, err := protoutils.StructToStructPb(params)
		if err != nil {
			rc.Logger().CWarnf(ctx, "failed to convert extra params for resource %s with error: %s", name.Name, err)
			continue
		}
		p := &pb.StopExtraParameters{
			Name:   rprotoutils.ResourceNameToProto(name),
			Params: param,
		}
		e = append(e, p)
	}
	_, err := rc.client.StopAll(ctx, &pb.StopAllRequest{Extra: e})
	return err
}

// Log sends a log entry to the server. To be used by Golang modules wanting to
// log over gRPC and not by normal Golang SDK clients.
func (rc *RobotClient) Log(ctx context.Context, log zapcore.Entry, fields []zap.Field) error {
	caller, err := protoutils.StructToStructPb(logging.WrapEntryCaller(log.Caller))
	if err != nil {
		caller = nil
	}

	fieldsP := make([]*structpb.Struct, 0, len(fields))
	for _, field := range fields {
		fieldP, err := logging.FieldToProto(field)
		if err != nil {
			return err
		}
		fieldsP = append(fieldsP, fieldP)
	}

	logRequest := &pb.LogRequest{
		// No batching for now (one LogEntry at a time).
		Logs: []*commonpb.LogEntry{{
			// Leave out Host; Host is not currently meaningful.
			Level:      log.Level.String(),
			Time:       timestamppb.New(log.Time),
			LoggerName: log.LoggerName,
			Message:    log.Message,
			Caller:     caller,
			// Leave out Caller; Caller is already in Message field above. We put
			// the Caller in Message as other languages may also do this in the
			// future. We do not want other languages to have to force their caller
			// information into a struct that looks like zapcore.EntryCaller.
			Stack:  log.Stack,
			Fields: fieldsP,
		}},
	}

	_, err = rc.client.Log(ctx, logRequest)
	return err
}

// CloudMetadata returns app-related information about the machine.
//
//	metadata, err := machine.CloudMetadata(ctx.Background())
func (rc *RobotClient) CloudMetadata(ctx context.Context) (cloud.Metadata, error) {
	req := &pb.GetCloudMetadataRequest{}
	resp, err := rc.client.GetCloudMetadata(ctx, req)
	if err != nil {
		return cloud.Metadata{}, err
	}
	return rprotoutils.MetadataFromProto(resp), nil
}

// RestartModule restarts a running module by name or ID.
func (rc *RobotClient) RestartModule(ctx context.Context, req robot.RestartModuleRequest) error {
	reqPb := &pb.RestartModuleRequest{}
	if len(req.ModuleID) > 0 {
		reqPb.IdOrName = &pb.RestartModuleRequest_ModuleId{ModuleId: req.ModuleID}
	} else {
		reqPb.IdOrName = &pb.RestartModuleRequest_ModuleName{ModuleName: req.ModuleName}
	}
	_, err := rc.client.RestartModule(ctx, reqPb)
	if err != nil {
		return err
	}
	return nil
}

// Shutdown shuts down the robot. May return DeadlineExceeded error if shutdown request times out,
// or if robot server shuts down before having a chance to send a response. May return Unavailable error
// if server is unavailable, or if robot server is in the process of shutting down when response is ready.
func (rc *RobotClient) Shutdown(ctx context.Context) error {
	reqPb := &pb.ShutdownRequest{}
	_, err := rc.client.Shutdown(ctx, reqPb)
	if err != nil {
		if status, ok := status.FromError(err); ok {
			switch status.Code() { //nolint:exhaustive
			case codes.Internal, codes.Unknown:
				break
			case codes.Unavailable:
				rc.Logger().CWarnw(ctx, "server unavailable, likely due to successful robot shutdown")
				return err
			case codes.DeadlineExceeded:
				rc.Logger().CWarnw(ctx, "request timeout, robot shutdown may still be successful")
				return err
			default:
				return err
			}
		} else {
			return err
		}
	}
	rc.Logger().CDebug(ctx, "robot shutdown successful")
	return nil
}

// MachineStatus returns the current status of the robot.
func (rc *RobotClient) MachineStatus(ctx context.Context) (robot.MachineStatus, error) {
	mStatus := robot.MachineStatus{}

	req := &pb.GetMachineStatusRequest{}
	resp, err := rc.client.GetMachineStatus(ctx, req)
	if err != nil {
		return mStatus, err
	}

	if resp.Config != nil {
		mStatus.Config = config.Revision{
			Revision:    resp.Config.Revision,
			LastUpdated: resp.Config.LastUpdated.AsTime(),
		}
	}

	mStatus.Resources = make([]resource.Status, 0, len(resp.Resources))
	for _, pbResStatus := range resp.Resources {
		resStatus := resource.Status{
			NodeStatus: resource.NodeStatus{
				Name:        rprotoutils.ResourceNameFromProto(pbResStatus.Name),
				LastUpdated: pbResStatus.LastUpdated.AsTime(),
				Revision:    pbResStatus.Revision,
			},
			CloudMetadata: rprotoutils.MetadataFromProto(pbResStatus.CloudMetadata),
		}
		resStatus.Name.Remote = pbResStatus.GetRemote()

		switch pbResStatus.Reachability {
		case pb.ResourceStatus_REACHABILITY_UNSPECIFIED:
			resStatus.Reachability = resource.ReachabilityUnknown
		case pb.ResourceStatus_REACHABILITY_REACHABLE:
			resStatus.Reachability = resource.ReachabilityReachable
		case pb.ResourceStatus_REACHABILITY_REMOTE_DISCONNECTED:
			resStatus.Reachability = resource.ReachabilityRemoteDisconnected
		case pb.ResourceStatus_REACHABILITY_SHADOWED_BY_LOCAL:
			resStatus.Reachability = resource.ReachabilityShadowedByLocal
		case pb.ResourceStatus_REACHABILITY_AMBIGUOUS_REMOTE:
			resStatus.Reachability = resource.ReachabilityAmbiguousRemote
		}

		switch pbResStatus.State {
		case pb.ResourceStatus_STATE_UNSPECIFIED:
			rc.logger.CErrorw(ctx, "received resource in an unspecified state", "resource", resStatus.Name.String())
			resStatus.State = resource.NodeStateUnknown
		case pb.ResourceStatus_STATE_UNCONFIGURED:
			resStatus.State = resource.NodeStateUnconfigured
		case pb.ResourceStatus_STATE_CONFIGURING:
			resStatus.State = resource.NodeStateConfiguring
		case pb.ResourceStatus_STATE_READY:
			resStatus.State = resource.NodeStateReady
		case pb.ResourceStatus_STATE_REMOVING:
			resStatus.State = resource.NodeStateRemoving
		case pb.ResourceStatus_STATE_UNHEALTHY:
			resStatus.State = resource.NodeStateUnhealthy
			if pbResStatus.Error != "" {
				resStatus.Error = errors.New(pbResStatus.Error)
			}
		}

		mStatus.Resources = append(mStatus.Resources, resStatus)
	}

	if resp.GetModules() != nil {
		mStatus.Modules = make([]modulestatus.Status, 0, len(resp.GetModules()))
		for _, pbModStatus := range resp.GetModules() {
			modStatus := modulestatus.Status{
				Name:                pbModStatus.GetModuleName(),
				LastUpdated:         pbModStatus.GetLastUpdated().AsTime(),
				ConsecutiveFailures: uint(pbModStatus.GetConsecutiveFailures()),
				Version:             pbModStatus.GetVersion(),
			}

			switch pbModStatus.GetState() {
			case pb.ModuleStatus_STATE_UNSPECIFIED:
				rc.logger.CErrorw(ctx, "received module in an unspecified state", "module", modStatus.Name)
				modStatus.State = modulestatus.ModuleStateUnknown
			case pb.ModuleStatus_STATE_PENDING:
				modStatus.State = modulestatus.ModuleStatePending
			case pb.ModuleStatus_STATE_STARTING:
				modStatus.State = modulestatus.ModuleStateStarting
			case pb.ModuleStatus_STATE_READY:
				modStatus.State = modulestatus.ModuleStateReady
			case pb.ModuleStatus_STATE_UNHEALTHY:
				modStatus.State = modulestatus.ModuleStateUnhealthy
			case pb.ModuleStatus_STATE_CLOSING:
				modStatus.State = modulestatus.ModuleStateClosing
			}
			if pbModStatus.GetError() != "" {
				modStatus.Error = errors.New(pbModStatus.GetError())
			}

			mStatus.Modules = append(mStatus.Modules, modStatus)
		}
	}

	switch resp.State {
	case pb.GetMachineStatusResponse_STATE_UNSPECIFIED:
		rc.logger.CError(ctx, "received unspecified machine state")
		mStatus.State = robot.StateUnknown
	case pb.GetMachineStatusResponse_STATE_INITIALIZING:
		mStatus.State = robot.StateInitializing
	case pb.GetMachineStatusResponse_STATE_RUNNING:
		mStatus.State = robot.StateRunning
	}

	if resp.GetJobStatuses() != nil {
		tspbToTime := func(tspb *timestamppb.Timestamp, _ int) time.Time {
			return tspb.AsTime()
		}
		mStatus.JobStatuses = make(map[string]robot.JobStatus, len(resp.GetJobStatuses()))
		for _, js := range resp.GetJobStatuses() {
			mStatus.JobStatuses[js.GetJobName()] = robot.JobStatus{
				RecentSuccessfulRuns: lo.Map(js.GetRecentSuccessfulRuns(), tspbToTime),
				RecentFailedRuns:     lo.Map(js.GetRecentFailedRuns(), tspbToTime),
			}
		}
	}

	if resp.GetPackages() != nil {
		mStatus.Packages = make([]packages.PackageStatus, 0, len(resp.GetPackages()))
		for _, pbPkgStatus := range resp.GetPackages() {
			pkgStatus, err := packages.PackageStatusFromProto(pbPkgStatus)
			if err != nil {
				rc.logger.CWarnw(ctx, "invalid package status from server", "package", pkgStatus.Name, "error", err)
			}
			mStatus.Packages = append(mStatus.Packages, pkgStatus)
		}
	}

	if pbMaint := resp.GetMaintenanceStatus(); pbMaint != nil {
		mStatus.MaintenanceStatus = &robot.MaintenanceStatus{
			Allowed: pbMaint.GetAllowed(),
			Reason:  pbMaint.GetReason(),
		}
	}

	return mStatus, nil
}

// Version returns version information about the machine.
func (rc *RobotClient) Version(ctx context.Context) (robot.VersionResponse, error) {
	mVersion := robot.VersionResponse{}

	resp, err := rc.client.GetVersion(ctx, &pb.GetVersionRequest{})
	if err != nil {
		return mVersion, err
	}

	mVersion.Platform = resp.Platform
	mVersion.Version = resp.Version
	mVersion.APIVersion = resp.ApiVersion

	return mVersion, nil
}

// SendTraces sends OTLP spans to be recorded by viam server. It should only be
// called from modules.
func (rc *RobotClient) SendTraces(ctx context.Context, spans []*otlpv1.ResourceSpans) error {
	req := &pb.SendTracesRequest{ResourceSpans: spans}
	_, err := rc.client.SendTraces(ctx, req)
	return err
}

// UploadDataFromPath uploads a file or directory from the robot to the cloud via the data manager.
func (rc *RobotClient) UploadDataFromPath(ctx context.Context, path string, md *datasyncpb.UploadMetadata, extra map[string]interface{}) (
	robot.UploadDataFromPathResult, error,
) {
	ext, err := protoutils.StructToStructPb(extra)
	if err != nil {
		return robot.UploadDataFromPathResult{}, err
	}
	resp, err := rc.client.UploadDataFromPath(ctx, &pb.UploadDataFromPathRequest{
		Path:           path,
		UploadMetadata: md,
		Extra:          ext,
	})
	if err != nil {
		return robot.UploadDataFromPathResult{}, err
	}
	return robot.UploadDataFromPathResult{
		FilesUploaded: resp.GetFilesUploaded(),
		FilesFailed:   resp.GetFilesFailed(),
		BytesUploaded: resp.GetBytesUploaded(),
		BytesTotal:    resp.GetBytesTotal(),
		IDs:           resp.GetIds(),
	}, nil
}

// Tunnel tunnels data to/from the read writer from/to the destination port on the server. This
// function will close the connection passed in as part of cleanup.
func (rc *RobotClient) Tunnel(ctx context.Context, conn io.ReadWriteCloser, dest int) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	client, err := rc.client.Tunnel(ctx)
	if err != nil {
		return err
	}

	if err := client.Send(&pb.TunnelRequest{
		DestinationPort: uint32(dest),
	}); err != nil {
		return err
	}
	rc.Logger().CInfow(ctx, "creating tunnel to server", "port", dest)
	var (
		wg              sync.WaitGroup
		readerSenderErr error

		timerMu sync.Mutex
		timer   *time.Timer
	)
	connClosed := make(chan struct{})
	rsDone := make(chan struct{})
	wg.Add(1)
	utils.PanicCapturingGo(func() {
		defer func() {
			// We communicate an end to the stream by calling CloseSend().
			// Close the channel first so that network errors can be filtered
			// and prevented in the RecvWriterLoop.
			close(rsDone)
			utils.UncheckedError(client.CloseSend())

			// Schedule a task to cancel the context if we do not exit out of the recvWriterLoop within 5 seconds.
			// This will close the client, meaning client.Recv() in the RecvWriterLoop will exit and return an error.
			//
			// NOTE(cheukt): This may cause DEBUG messages from WebRTC stating `no stream for id; discarding`
			// to show up because the handler will have exited before we receive the last messages from the server.
			// This is not an issue and is expected.
			timerMu.Lock()
			timer = time.AfterFunc(5*time.Second, cancel)
			timerMu.Unlock()
			wg.Done()
		}()
		// a max of 32kb will be sent per message (based on io.Copy's default buffer size)
		sendFunc := func(data []byte) error { return client.Send(&pb.TunnelRequest{Data: data}) }
		readerSenderErr = tunnel.ReaderSenderLoop(ctx, conn, sendFunc, connClosed, rc.logger.WithFields("loop", "reader/sender"))
	})

	recvFunc := func() ([]byte, error) {
		resp, err := client.Recv()
		if err != nil {
			return nil, err
		}
		return resp.Data, nil
	}
	recvWriterErr := tunnel.RecvWriterLoop(ctx, recvFunc, conn, rsDone, rc.logger.WithFields("loop", "recv/writer"))
	timerMu.Lock()
	// cancel the timer if we've successfully returned from the RecvWriterLoop
	if timer != nil {
		timer.Stop()
	}
	timerMu.Unlock()

	// We close the connection to unblock the reader/sender loop, which is not clean
	// but there isn't a cleaner way to exit from the reader/sender loop.
	// Close the channel first so that network errors can be filtered
	// and prevented in the ReaderSenderLoop.
	close(connClosed)
	utils.UncheckedError(conn.Close())

	wg.Wait()
	rc.Logger().CInfow(ctx, "tunnel to server closed", "port", dest)
	return errors.Join(readerSenderErr, recvWriterErr)
}

// ListTunnels lists all available tunnels configured on the robot.
func (rc *RobotClient) ListTunnels(ctx context.Context) ([]config.TrafficTunnelEndpoint, error) {
	var ttes []config.TrafficTunnelEndpoint

	resp, err := rc.client.ListTunnels(ctx, &pb.ListTunnelsRequest{})
	if err != nil {
		return ttes, err
	}

	for _, protoTTE := range resp.Tunnels {
		if protoTTE == nil {
			continue
		}

		tte := config.TrafficTunnelEndpoint{
			Port:              int(protoTTE.Port),
			ConnectionTimeout: protoTTE.ConnectionTimeout.AsDuration(),
		}
		ttes = append(ttes, tte)
	}

	return ttes, nil
}

// SetPeerConnection is only to be called internally from modules.
func (rc *RobotClient) SetPeerConnection(pc *webrtc.PeerConnection) {
	rc.mu.Lock()
	rc.pc = pc
	rc.mu.Unlock()
}

func (rc *RobotClient) getClientConn() rpc.ClientConn {
	// Must be called with `rc.mu` in ReadLock+ mode.
	if rc.sharedConn != nil {
		return rc.sharedConn
	}

	if rc.pc == nil {
		return &rc.conn
	}

	rc.sharedConn = grpc.NewSharedConnForModule(&rc.conn, rc.pc, rc.logger.Sublogger("shared_conn"))
	return rc.sharedConn
}

type viamClientInfoKeyType int

const viamClientInfoKeyID = viamClientInfoKeyType(iota)

// GetViamClientInfo returns the client info (("", false) if not set or non-string) for
// the request. The client info will look like
// "[type-of-sdk];[sdk-version];[api-version]".
func GetViamClientInfo(ctx context.Context) (string, bool) {
	valI := ctx.Value(viamClientInfoKeyID)
	if val, ok := valI.(string); ok {
		return val, true
	}

	return "", false
}

const viamClientInfoMetadataKey = "viam_client"

// ViamClientInfoUnaryServerInterceptor examines the incoming metadata for the
// "viam_client" key and, if found, attaches its associated value to the context so that
// the value may accessed by the `handler` (and any function/method it calls) if needed.
// The value associated with this key should be the one set by all SDKs by client
// interceptors like the ones below, and will be in the form
// "[type-of-sdk];[sdk-version];[api-version]".
func ViamClientInfoUnaryServerInterceptor(
	ctx context.Context,
	req interface{},
	info *googlegrpc.UnaryServerInfo,
	handler googlegrpc.UnaryHandler,
) (interface{}, error) {
	meta, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return handler(ctx, req)
	}

	values := meta.Get(viamClientInfoMetadataKey)
	if len(values) == 1 {
		ctx = context.WithValue(ctx, viamClientInfoKeyID, values[0])
		ctx = metadata.AppendToOutgoingContext(ctx, viamClientInfoMetadataKey, values[0])
	}

	return handler(ctx, req)
}

func unaryClientInterceptor() googlegrpc.UnaryClientInterceptor {
	return func(
		ctx context.Context,
		method string,
		req, reply interface{},
		cc *googlegrpc.ClientConn,
		invoker googlegrpc.UnaryInvoker,
		opts ...googlegrpc.CallOption,
	) error {
		md := robot.Version
		stringMd := fmt.Sprintf("go;%s;%s", md.Version, md.APIVersion)
		ctx = metadata.AppendToOutgoingContext(ctx, viamClientInfoMetadataKey, stringMd)
		return invoker(ctx, method, req, reply, cc, opts...)
	}
}

func streamClientInterceptor() googlegrpc.StreamClientInterceptor {
	return func(
		ctx context.Context,
		desc *googlegrpc.StreamDesc,
		cc *googlegrpc.ClientConn,
		method string,
		streamer googlegrpc.Streamer,
		opts ...googlegrpc.CallOption,
	) (cs googlegrpc.ClientStream, err error) {
		md := robot.Version
		stringMd := fmt.Sprintf("go;%s;%s", md.Version, md.APIVersion)
		ctx = metadata.AppendToOutgoingContext(ctx, viamClientInfoMetadataKey, stringMd)
		return streamer(ctx, desc, cc, method, opts...)
	}
}
